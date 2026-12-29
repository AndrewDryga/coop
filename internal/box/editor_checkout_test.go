package box

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/testutil/wait"
)

func editorFixture(t *testing.T) (*config.Config, runtime.Runtime, RunSpec) {
	t.Helper()
	projectBuildEndpoint(t)
	script := filepath.Join(t.TempDir(), "docker")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ncase \" $* \" in *' ps '*) exit 0;; *) exit 2;; esac\n"), 0700); err != nil {
		t.Fatal(err)
	}
	repo, _, _, _ := sourcePair(t)
	spec := RunSpec{Ctx: t.Context(), Repo: repo, Workdir: repo, ActivityRepo: repo, ActivitySession: "acp-original", ActivityKind: forkspace.ExecutionACP}
	return &config.Config{ConfigDir: t.TempDir(), LocalDir: t.TempDir()}, runtime.Runtime{Name: script}, spec
}

func TestEditorSkipsIgnoredBuildTrees(t *testing.T) {
	cfg, rt, spec := editorFixture(t)
	host := spec.Repo
	putHostFile(t, host, ".gitignore", "target/\ndist/\nbuild/\nlocal/\n", 0644)
	putHostFile(t, host, "build/tracked", "source", 0644)
	localFixtureGit(t, host, "add", "-f", "build/tracked", ".gitignore")
	localFixtureGit(t, host, "commit", "-qm", "tracked build input")
	putHostFile(t, host, "local/input", "ignored input", 0644)
	putHostFile(t, host, "untracked", "work in progress", 0644)
	putHostFile(t, host, "client/dist/bundle", "bundle", 0644)
	const output = "nested/target/cache"
	putHostFile(t, host, output, "", 0644)
	const size = 100 << 20
	if err := os.Truncate(filepath.Join(host, output), size); err != nil {
		t.Fatal(err)
	}
	for _, cache := range []bool{false, true} {
		cfg.Cache, spec.Cache = cache, cache
		key := ""
		for turn := range 2 {
			e, err := OpenEditorCheckout(cfg, rt, spec, key)
			if err != nil {
				t.Fatal(err)
			}
			key = e.Key()
			work := e.Workspace()
			if turn == 0 {
				putHostFile(t, work, "nested/target/local", "private build", 0644)
				putHostFile(t, work, "from-editor", "edit", 0644)
				putHostFile(t, host, "from-host", "save", 0644)
			}
			g, err := e.Stop(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := g.Close(); err != nil {
				t.Fatal(err)
			}
			assertSource(t, work, "build/tracked", "source")
			assertSource(t, work, "local/input", "ignored input")
			assertSource(t, host, "from-editor", "edit")
			assertSource(t, work, "from-host", "save")
			assertSource(t, work, "nested/target/local", "private build")
			if _, err := os.Stat(filepath.Join(host, "nested/target/local")); !os.IsNotExist(err) {
				t.Fatal("published private output")
			}
			assertSource(t, work, "untracked", "work in progress")
			if info, err := os.Stat(filepath.Join(work, output)); !os.IsNotExist(err) {
				t.Fatalf("turn %d copied ignored output: %v, %v", turn, info, err)
			}
			if _, err := os.Stat(filepath.Join(work, "client/dist")); !os.IsNotExist(err) {
				t.Fatal("copied ignored distribution")
			}
			if info, err := os.Stat(filepath.Join(host, output)); err != nil || info.Size() != size {
				t.Fatal("changed host output")
			}
		}
	}
}

func TestEditorCheckoutHandoff(t *testing.T) {
	cfg, rt, spec := editorFixture(t)
	launch, cancel := context.WithCancel(t.Context())
	spec.Ctx = launch
	defer cancel()
	editor, err := OpenEditorCheckout(cfg, rt, spec, "")
	if err != nil {
		t.Fatal(err)
	}
	key := editor.Key()
	var refs []*os.File
	attach := func(editor *EditorCheckout, spec RunSpec) (*GateCheckout, RunSpec) {
		t.Helper()
		lease, err := editor.Lend()
		if err != nil {
			t.Fatal(err)
		}
		refs = append(refs, lease)
		t.Cleanup(func() { lease.Close() })
		other, err := os.Open(lease.Name())
		if err != nil {
			t.Fatal(err)
		}
		defer other.Close()
		if g, _, err := AttachEditorCheckout(cfg, rt, spec, key, other); err == nil {
			g.Close()
			t.Fatal("accepted unrelated descriptor")
		}
		wrong := spec
		wrong.ActivitySession = "different"
		if g, _, err := AttachEditorCheckout(cfg, rt, wrong, key, lease); err == nil {
			g.Close()
			t.Fatal("accepted wrong supervisor")
		}
		g, run, err := AttachEditorCheckout(cfg, rt, spec, key, lease)
		if err != nil {
			t.Fatal(err)
		}
		if run.Workdir != spec.Repo || run.Repo == spec.Repo || !g.accepts(run) {
			t.Fatal("lost editor binding")
		}
		if err := g.PublishSession(t.Context()); err == nil {
			t.Fatal("published in a child")
		}
		return g, run
	}
	active, first := attach(editor, spec)
	spec.ActivityRole = forkspace.ExecutionRoleWarm
	spare, second := attach(editor, spec)
	if first.Repo != second.Repo {
		t.Fatal("split editor checkout")
	}
	putHostFile(t, first.Repo, "source", "staged", 0644)
	localFixtureGit(t, first.Repo, "add", "source")
	if err := active.bindServices(editor.rt, first.Repo, "original"); err != nil || active.stopServices != nil {
		t.Fatalf("child acquired service cleanup: %v", err)
	}
	if err := active.bindServices(editor.rt, first.Repo, "different"); err == nil {
		t.Fatal("changed service owner")
	}
	if err := active.Close(); err != nil {
		t.Fatal(err)
	}
	if got := localFixtureGit(t, second.Repo, "show", ":source"); got != "staged" {
		t.Fatalf("warm handoff lost staging: %s", got)
	}
	if err := spare.Close(); err != nil {
		t.Fatal(err)
	}
	for _, lease := range refs {
		lease.Close()
	}
	cancel()
	spec.Ctx = t.Context()
	owner, err := editor.Stop(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := editor.Lend(); err == nil {
		t.Fatal("resurrected stopped session")
	}
	if err := owner.Close(); err != nil {
		t.Fatal(err)
	}
	spec.ActivitySession = "acp-after-reload"
	editor, err = OpenEditorCheckout(cfg, rt, spec, key)
	if err != nil {
		t.Fatal(err)
	}
	fresh, run := attach(editor, spec)
	if run.Repo != first.Repo {
		t.Fatal("reload lost private work")
	}
	putHostFile(t, run.Repo, "source", "working", 0644)
	if err := fresh.Close(); err != nil {
		t.Fatal(err)
	}
	owner, err = editor.Stop(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	if err := owner.PublishSession(t.Context()); err != nil {
		t.Fatal(err)
	}
	assertSource(t, spec.Repo, "source", "working")
	if got := localFixtureGit(t, spec.Repo, "show", ":source"); got != "staged" {
		t.Fatalf("publication lost staging: %s", got)
	}
}

func TestEditorCheckoutRequiresRetirement(t *testing.T) {
	cfg, rt, spec := editorFixture(t)
	editor, err := OpenEditorCheckout(cfg, rt, spec, "")
	if err != nil {
		t.Fatal(err)
	}
	lease, err := editor.Lend()
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	child, _, err := AttachEditorCheckout(cfg, rt, spec, editor.Key(), lease)
	if err != nil {
		t.Fatal(err)
	}
	defer child.Close()
	if g, err := editor.Stop(context.Background(), nil); err == nil || g != nil {
		t.Fatal("published with live child")
	}
	if _, err := editor.Stop(t.Context(), nil); !errors.Is(err, errCheckoutStopped) {
		t.Fatal("stopped twice")
	}
}

func TestEditorLiveSaves(t *testing.T) {
	cfg, rt, spec := editorFixture(t)
	ctx, host := t.Context(), spec.Repo
	putHostFile(t, host, ".private/first.log", "local", 0644)
	putHostFile(t, host, ".git/info/exclude", "out/\n", 0644)
	head := localFixtureGit(t, host, "rev-parse", "HEAD")
	e, err := OpenEditorCheckout(cfg, rt, spec, "")
	if err != nil {
		t.Fatal(err)
	}
	stop := func() *GateCheckout {
		t.Helper()
		g, err := e.Stop(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		return g
	}
	work, key := e.Workspace(), e.Key()
	await := func(dir, want string) {
		t.Helper()
		wait.For(t, "live save of "+want, func() bool {
			b, err := os.ReadFile(filepath.Join(dir, "source"))
			return err == nil && string(b) == want
		})
	}
	for name, target := range map[string]string{"alias": "source", "out/cache": "../source"} {
		if err := os.MkdirAll(filepath.Join(work, filepath.Dir(name)), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(work, name)); err != nil {
			t.Fatal(err)
		}
	}
	wait.For(t, "the links only the agent has", func() bool {
		held, err := e.HeldFiles()
		return err == nil && len(held) == 2 && slices.Equal(e.Unignored(ctx, held), []HeldFile{{"alias", heldLink}})
	})
	putHostFile(t, host, "source", "my draft", 0644)
	await(work, "my draft")
	localFixtureGit(t, host, "add", "source")
	putHostFile(t, host, "source", "newer local edit", 0644)
	await(work, "newer local edit")
	putHostFile(t, work, "source", "polished", 0644)
	await(host, "polished")
	if localFixtureGit(t, host, "show", ":source") != "my draft" {
		t.Fatal("exchanging saves changed the staged draft")
	}
	localFixtureGit(t, work, "commit", "-qm", "polish", "--only", "source")
	// Include a save made after the commit, regardless of watcher timing.
	putHostFile(t, work, "source", "final", 0644)
	g := stop()
	defer g.Close()
	assertSource(t, host, "source", "final")
	// Both folders hold the same file, so the commit lands. What the
	// person staged is theirs and stays staged.
	requests := g.draft.edits.stage.Name()
	putHostFile(t, requests, sessionTasksFile, `[{"task":"first"}]`, 0600)
	closed := 0
	publish := func(g *GateCheckout) {
		t.Helper()
		if err := g.PublishSession(WithSessionCompletions(ctx, func(string, string, []string, json.RawMessage) error {
			closed++
			return nil
		})); err != nil {
			t.Fatal(err)
		}
	}
	publish(g)
	if closed != 1 {
		t.Fatal("the commit landed without closing its task")
	}
	check := func(committed, staged, saved string) {
		t.Helper()
		for ref, want := range map[string]string{"HEAD:source": committed, ":source": staged, ":src/draft": "staged"} {
			if got := localFixtureGit(t, host, "show", ref); got != want {
				t.Fatalf("%s is %q in the project, want %q", ref, got, want)
			}
		}
		assertSource(t, host, "source", saved)
	}
	check("polished", "my draft", "final")
	if got := localFixtureGit(t, host, "rev-parse", "HEAD~1"); got != head {
		t.Fatalf("published on %s, want %s", got, head)
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	// Project checks can create new logs while the editor reconnects.
	log := ".private/run/check.log"
	putHostFile(t, host, log, "local", 0644)
	e, err = OpenEditorCheckout(cfg, rt, spec, key)
	if err != nil {
		t.Fatal(err)
	}
	putHostFile(t, host, "source", "local after reconnect", 0644)
	await(work, "local after reconnect")
	putHostFile(t, work, "source", "another turn", 0644)
	await(host, "another turn")
	assertSource(t, work, log, "")
	check("polished", "my draft", "another turn")
	if e.CheckpointDue(ctx) {
		t.Fatal("an ordinary save would restart the adapter")
	}
	draftBlob := localFixtureGit(t, host, "rev-parse", ":source")
	// Once the person unstages the file, their index follows its commits again.
	localFixtureGit(t, host, "restore", "--staged", "--", "source")
	localFixtureGit(t, work, "commit", "-qm", "another turn", "--only", "source")
	if !e.CheckpointDue(ctx) {
		t.Fatal("missed a new commit")
	}
	g = stop()
	defer g.Close()
	// Staging the file again at the last moment stops this update. The next
	// one takes that into account.
	hostFilePublishStep = func(step string, _ *os.File, _ string) error {
		if step == "session-prepared" {
			localFixtureGit(t, host, "update-index", "--cacheinfo", "100644,"+draftBlob+",source")
		}
		return nil
	}
	defer func() { hostFilePublishStep = nil }()
	if err := g.PublishSession(ctx); err == nil {
		t.Fatal("published over new staging")
	}
	check("polished", "my draft", "another turn")
	hostFilePublishStep = nil
	publish(g)
	check("another turn", "my draft", "another turn")
}

// A conflict on the file is not a shared edit: the commit still waits.
func TestEditorHoldsACommitOfAConflictingFile(t *testing.T) {
	for _, staged := range []bool{false, true} {
		cfg, rt, spec := editorFixture(t)
		ctx, host := t.Context(), spec.Repo
		e, err := OpenEditorCheckout(cfg, rt, spec, "")
		if err != nil {
			t.Fatal(err)
		}
		work := e.Workspace()
		putHostFile(t, work, "source", "agent", 0644)
		localFixtureGit(t, work, "commit", "-qm", "agent", "--only", "source")
		g, err := e.Stop(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer g.Close()
		// The writers have stopped, so no save carries this one across.
		putHostFile(t, host, "source", "person", 0644)
		if staged {
			localFixtureGit(t, host, "add", "source")
		}
		head, index := localFixtureGit(t, host, "rev-parse", "HEAD"), localFixtureGit(t, host, "ls-files", "-s")
		if err := g.PublishSession(ctx); err == nil {
			t.Fatal("published over the person's own version")
		}
		assertSource(t, host, "source", "person")
		assertSource(t, work, "source", "agent")
		if localFixtureGit(t, host, "rev-parse", "HEAD") != head || localFixtureGit(t, host, "ls-files", "-s") != index {
			t.Fatal("a held commit changed the project's Git")
		}
	}
}

// Work the project had before the session, staged, unstaged or untracked, is
// in both folders too. A commit of such a file lands and leaves the rest.
func TestEditorCommitsAFileThePersonAlreadyChanged(t *testing.T) {
	cfg, rt, spec := editorFixture(t)
	ctx, host := t.Context(), spec.Repo // src/draft is staged and edited
	putHostFile(t, host, "source", "dirty", 0644)
	putHostFile(t, host, "untracked", "new", 0644)
	putHostFile(t, host, "added", "added", 0644)
	localFixtureGit(t, host, "add", "added")
	if err := os.Remove(filepath.Join(host, "src/gone")); err != nil {
		t.Fatal(err)
	}
	e, err := OpenEditorCheckout(cfg, rt, spec, "")
	if err != nil {
		t.Fatal(err)
	}
	work := e.Workspace()
	localFixtureGit(t, work, "add", "-A", "source", "untracked", "added", "src")
	localFixtureGit(t, work, "commit", "-qm", "all of it")
	g, err := e.Stop(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	if err := g.PublishSession(ctx); err != nil {
		t.Fatal(err)
	}
	for ref, want := range map[string]string{"HEAD:source": "dirty", ":source": "dirty", "HEAD:untracked": "new", ":untracked": "new", "HEAD:added": "added", ":added": "added", "HEAD:src/draft": "unstaged", ":src/draft": "staged"} {
		if got := localFixtureGit(t, host, "show", ref); got != want {
			t.Fatalf("%s is %q, want %q", ref, got, want)
		}
	}
	if got := localFixtureGit(t, host, "status", "--porcelain"); got != "MM src/draft" {
		t.Fatalf("the project has other changes: %q", got)
	}
}

func TestEditorCommitsFileThatBecameFolder(t *testing.T) {
	cfg, rt, spec := editorFixture(t)
	ctx, host := t.Context(), spec.Repo
	localFixtureGit(t, host, "reset", "-q", "--hard")
	e, err := OpenEditorCheckout(cfg, rt, spec, "")
	if err != nil {
		t.Fatal(err)
	}
	work := e.Workspace()
	if err := os.Remove(filepath.Join(work, "source")); err != nil {
		t.Fatal(err)
	}
	putHostFile(t, work, "source/part", "moved", 0644)
	localFixtureGit(t, work, "add", "-A", "source")
	localFixtureGit(t, work, "commit", "-qm", "split source")
	tip := localFixtureGit(t, work, "rev-parse", "HEAD")
	g, err := e.Stop(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	if err := g.PublishSession(ctx); err != nil {
		t.Fatal(err)
	}
	assertSource(t, host, "source/part", "moved")
	if localFixtureGit(t, host, "rev-parse", "HEAD") != tip || localFixtureGit(t, host, "status", "--porcelain", "--", "source") != "" {
		t.Fatal("the project did not receive the commit")
	}
}

// A commit pauses the live sync, so publication itself has to replace the
// folder. The commit of another agent then reaches a session the same way.
func TestEditorCommitsFolderThatBecameFile(t *testing.T) {
	cfg, rt, spec := editorFixture(t)
	ctx, host := t.Context(), spec.Repo
	localFixtureGit(t, host, "reset", "-q", "--hard")
	putHostFile(t, host, "parts/a", "a", 0644)
	putHostFile(t, host, "parts/deep/b", "b", 0644)
	putHostFile(t, host, "docs/deep/c", "c", 0644)
	localFixtureGit(t, host, "add", "parts", "docs")
	localFixtureGit(t, host, "commit", "-qm", "parts")
	join := func(dir, name string) {
		t.Helper()
		if err := os.RemoveAll(filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
		putHostFile(t, dir, name, "joined", 0644)
		localFixtureGit(t, dir, "add", "-A", name)
		localFixtureGit(t, dir, "commit", "-qm", "join "+name)
	}
	e, err := OpenEditorCheckout(cfg, rt, spec, "")
	if err != nil {
		t.Fatal(err)
	}
	g, err := e.Stop(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	work := e.Workspace()
	join(work, "parts")
	join(host, "docs")
	if err := g.PublishSession(ctx); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{host, work} {
		assertSource(t, dir, "parts", "joined")
		assertSource(t, dir, "docs", "joined")
		if got := localFixtureGit(t, dir, "log", "-2", "--format=%s"); got != "join parts\njoin docs" {
			t.Fatalf("commits %q", got)
		}
		if got := localFixtureGit(t, dir, "status", "--porcelain", "--", "parts", "docs"); got != "" {
			t.Fatalf("status %q", got)
		}
	}
}

// A file of the session in that folder holds the move before it removes any.
func TestEditorHoldsAFolderWithItsOwnFile(t *testing.T) {
	cfg, rt, spec := editorFixture(t)
	ctx, host := t.Context(), spec.Repo
	localFixtureGit(t, host, "reset", "-q", "--hard")
	putHostFile(t, host, "parts/a", "a", 0644)
	localFixtureGit(t, host, "add", "parts")
	localFixtureGit(t, host, "commit", "-qm", "parts")
	e, err := OpenEditorCheckout(cfg, rt, spec, "")
	if err != nil {
		t.Fatal(err)
	}
	g, err := e.Stop(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	work := e.Workspace()
	putHostFile(t, work, "parts/mine", "mine", 0644)
	if err := os.RemoveAll(filepath.Join(host, "parts")); err != nil {
		t.Fatal(err)
	}
	putHostFile(t, host, "parts", "joined", 0644)
	localFixtureGit(t, host, "add", "-A", "parts")
	localFixtureGit(t, host, "commit", "-qm", "join")
	var held *SessionFollowHeld
	if err := g.PublishSession(ctx); !errors.As(err, &held) || held.Path != "parts" || !held.Rebase {
		t.Fatalf("expected a hold on the folder, got %v", err)
	}
	assertSource(t, work, "parts/a", "a")
	assertSource(t, work, "parts/mine", "mine")
}

// Git records a rename that changes only letter case as a removal and a new
// file. On a disk that folds case both names open the one file.
func TestEditorCommitsCaseOnlyRename(t *testing.T) {
	for _, live := range []bool{true, false} {
		t.Run(fmt.Sprintf("live %t", live), func(t *testing.T) {
			cfg, rt, spec := editorFixture(t)
			ctx, host := t.Context(), spec.Repo
			localFixtureGit(t, host, "reset", "-q", "--hard")
			putHostFile(t, host, "docs/readme", "readme", 0644)
			putHostFile(t, host, "guides/one", "one", 0644)
			localFixtureGit(t, host, "add", "docs", "guides")
			localFixtureGit(t, host, "commit", "-qm", "docs")
			e, err := OpenEditorCheckout(cfg, rt, spec, "")
			if err != nil {
				t.Fatal(err)
			}
			work := e.Workspace()
			var g *GateCheckout
			stop := func() {
				t.Helper()
				if g, err = e.Stop(ctx, nil); err != nil {
					t.Fatal(err)
				}
			}
			if !live { // the watcher ends before it can carry the rename
				stop()
			}
			localFixtureGit(t, work, "mv", "source", "Source")
			localFixtureGit(t, work, "commit", "-qm", "rename source")
			putHostFile(t, work, "docs/readme", "edited", 0644)
			localFixtureGit(t, work, "mv", "docs/readme", "docs/Readme")
			localFixtureGit(t, work, "commit", "-qam", "rename and edit")
			localFixtureGit(t, work, "mv", "docs/Readme", "docs/README")
			putHostFile(t, work, "new", "new", 0644)
			localFixtureGit(t, work, "add", "new")
			localFixtureGit(t, work, "commit", "-qm", "rename again")
			localFixtureGit(t, work, "mv", "new", "New")
			localFixtureGit(t, work, "commit", "-qm", "rename a new file")
			localFixtureGit(t, work, "mv", "guides", "moving")
			localFixtureGit(t, work, "mv", "moving", "Guides")
			localFixtureGit(t, work, "commit", "-qm", "rename a folder")
			tip := localFixtureGit(t, work, "rev-parse", "HEAD")
			if live {
				stop()
			}
			defer func() { g.Close() }()
			if edits := g.draft.edits; !live && foldsCase(filepath.Join(host, "source")) {
				// A rename can meet a scan that read the old name first.
				putHostFile(t, host, "New", "new", 0644)
				for _, name := range []string{"new", "New"} {
					file, ok := readWorkingSource(edits.roots[1], name, false)
					if !ok {
						t.Fatal("cannot read the new file")
					}
					edits.Common[name] = workingVersion(file)
				}
			}
			if err := g.PublishSession(ctx); err != nil {
				t.Fatal(err)
			}
			for name, want := range map[string]string{"Source": "start", "docs/README": "edited", "New": "new"} {
				assertSource(t, host, name, want)
				if got := spelledIn(t, host, name); got != filepath.Base(name) {
					t.Fatalf("the project spells %s %q", name, got)
				}
			}
			if got := localFixtureGit(t, host, "rev-parse", "HEAD"); got != tip {
				t.Fatalf("the project is at %s, not the session's commit", got)
			}
			if got := spelledIn(t, host, "guides"); got != "Guides" {
				t.Fatalf("the project spells the folder %q", got)
			}
			for _, fold := range []string{"true", "false"} {
				if got := localFixtureGit(t, host, "-c", "core.ignorecase="+fold, "status", "--porcelain"); got != "" {
					t.Fatalf("status with ignorecase=%s: %q", fold, got)
				}
			}
		})
	}
}

// Two files whose names differ only in case cannot both reach a disk that
// folds it, and one a person made in the project is not the session's.
func TestSessionKeepsNamesOneDiskCannotHold(t *testing.T) {
	host, work, stage, _ := sourcePair(t)
	e := seedSourcePair(t, host, work, stage)
	e.editor, e.conflicts = true, map[string]bool{}
	base := localFixtureGit(t, work, "rev-parse", "HEAD")
	blob := localFixtureGit(t, work, "rev-parse", "HEAD:source")
	commit := func(rows ...string) string {
		t.Helper()
		localFixtureGit(t, work, "read-tree", base)
		for _, row := range rows {
			localFixtureGit(t, work, "update-index", "--add", "--cacheinfo", row)
		}
		tree := localFixtureGit(t, work, "write-tree")
		return localFixtureGit(t, work, "commit-tree", tree, "-p", base, "-m", "names")
	}
	both := commit("100644,"+blob+",twin", "100644,"+blob+",Twin")
	if _, _, err := e.sessionChanges(t.Context(), both, forkspace.ReviewedIndexUpdate{}); err == nil || !strings.Contains(err.Error(), "preserving an outside change") {
		t.Fatalf("accepted two spellings: %v", err)
	}
	e.Original["mine"] = sourceVersion{"untracked", 0644}
	e.Common["mine"] = e.Original["mine"]
	if _, _, err := e.sessionChanges(t.Context(), commit("100644,"+blob+",mine"), forkspace.ReviewedIndexUpdate{}); err == nil || !strings.Contains(err.Error(), "preceded the session") {
		t.Fatalf("claimed an untracked file: %v", err)
	}
}

func TestEditorLiveSaveBoundaries(t *testing.T) {
	ctx := t.Context()
	host, work, stage, git := sourcePair(t)
	git("update-index", "--assume-unchanged", "src/gone")
	e := seedSourcePair(t, host, work, stage)
	e.editor = true
	e.conflicts = map[string]bool{}
	if ready, _ := e.independentSaves(ctx, []string{"src/gone"}); len(ready) != 0 {
		t.Fatal("ignored an existing index flag")
	}
	// A large index keeps its fingerprint but drops the per-path shortcut.
	index := e.Index
	e.Index = [2]forkspace.SourceIndex{}
	if ready, _ := e.independentSaves(ctx, []string{"src/gone", "source"}); len(ready) != 1 || ready[0] != "source" {
		t.Fatalf("streaming index flags left %q eligible", ready)
	}
	e.Index = index
	w := sourceWatch{edits: e, last: e.first, pending: map[string]bool{}}
	scan := func() {
		t.Helper()
		if err := w.scan(ctx); err != nil {
			t.Fatal(err)
		}
	}
	// src/draft was already partially staged when the editor opened.
	putHostFile(t, work, "src/draft", "private stage", 0644)
	git("-C", work, "add", "src/draft")
	putHostFile(t, work, "src/draft", "editor save", 0644)
	putHostFile(t, work, "src/check.sh", "review first", 0644)
	putHostFile(t, host, "source", "outside", 0644)
	putHostFile(t, work, "source", "inside", 0644)
	scan()
	assertSource(t, host, "src/draft", "editor save")
	assertSource(t, host, "src/check.sh", "old helper")
	assertSource(t, host, "source", "outside")
	assertSource(t, work, "source", "inside")
	if !e.conflicts["source"] || localFixtureGit(t, host, "show", ":src/draft") != "staged" || localFixtureGit(t, work, "show", ":src/draft") != "private stage" {
		t.Fatal("lost a concurrent edit or an index entry")
	}
	git("update-index", "--no-assume-unchanged", "src/gone")
	git("update-index", "--skip-worktree", "src/gone")
	git("update-index", "--assume-unchanged", "source")
	git("-C", work, "commit", "-qm", "save draft", "--only", "src/draft")
	ready, observed := e.independentSaves(ctx, []string{"src/gone", "source", "src/draft"})
	if len(ready) != 1 || ready[0] != "src/draft" {
		t.Fatalf("unexpected live paths %q", ready)
	}
	putHostFile(t, work, "src/draft", "later", 0644)
	git("add", "src/draft")
	if _, err := e.reconcileAt(ctx, ready, observed); !errors.Is(err, errSourceTransition) {
		t.Fatalf("did not notice staging during transfer: %v", err)
	}
	assertSource(t, host, "src/draft", "editor save")
	git("-C", work, "switch", "-qc", "other")
	scan()
	assertSource(t, host, "src/draft", "editor save")
	git("-C", work, "switch", "-q", "main")
	scan()
	assertSource(t, host, "src/draft", "later")
	git("commit", "-qm", "host commit", "--only", "src/draft")
	putHostFile(t, work, "after", "still live", 0644)
	scan()
	assertSource(t, host, "after", "still live")
}

func awaitSource(t *testing.T, dir, name, want string) {
	t.Helper()
	for until := time.Now().Add(20 * time.Second); time.Now().Before(until); time.Sleep(20 * time.Millisecond) {
		if data, err := os.ReadFile(filepath.Join(dir, name)); err == nil && string(data) == want {
			time.Sleep(200 * time.Millisecond) // the baseline follows the file
			return
		}
	}
	assertSource(t, dir, name, want)
}

// Another agent or the person committing on the same branch is ordinary
// work in a shared folder. The session continues from their commit.
func TestEditorSessionFollowsTheProjectBranch(t *testing.T) {
	const base = "one\ntwo\nthree\nfour\nfive\n"
	scenarios := []string{"other-file", "re-sign", "same-file", "same-file-live", "same-file-later", "same-file-partly", "already-committed", "no-commit", "new-and-gone", "conflict", "moved-back", "unsaved-edit", "large-unsaved-edit", "merge-rules", "stop-then-commit"}
	for _, step := range []string{"follow-files", "follow-index", "follow-branch", "follow-host", "follow-record"} {
		scenarios = append(scenarios, "stop-at-"+step)
	}
	for _, scenario := range scenarios {
		t.Run(scenario, func(t *testing.T) {
			cfg, rt, spec := editorFixture(t)
			ctx, host := t.Context(), spec.Repo
			putHostFile(t, host, "shared", base, 0644)
			localFixtureGit(t, host, "add", "shared")
			localFixtureGit(t, host, "commit", "-qm", "shared", "--only", "shared")
			e, err := OpenEditorCheckout(cfg, rt, spec, "")
			if err != nil {
				t.Fatal(err)
			}
			work, key := e.Workspace(), e.Key()
			private := func(name, body string) {
				t.Helper()
				putHostFile(t, work, name, body, 0644)
				localFixtureGit(t, work, "commit", "-qm", "private "+name, "--only", name)
			}
			outside := func(name, body string) {
				t.Helper()
				putHostFile(t, host, name, body, 0644)
				localFixtureGit(t, host, "add", name)
				localFixtureGit(t, host, "commit", "-qm", "other editor")
			}
			// A completion request names the private commit it was made at.
			request := func() {
				t.Helper()
				body := fmt.Sprintf(`[{"Head":%q,"Root":"queue"}]`, localFixtureGit(t, work, "rev-parse", "HEAD"))
				putHostFile(t, e.g.draft.edits.stage.Name(), sessionTasksFile, body, 0600)
			}
			var completed []string
			publish := func(g *GateCheckout) error {
				return g.PublishSession(WithSessionCompletions(ctx, func(repo, tip string, _ []string, request json.RawMessage) error {
					var task struct{ Head string }
					if err := json.Unmarshal(request, &task); err != nil {
						return err
					}
					localFixtureGit(t, repo, "merge-base", "--is-ancestor", task.Head, tip)
					completed = append(completed, task.Head)
					return nil
				}))
			}
			want := map[string]string{"source": "private", "outside": "concurrent", "shared": base}
			commits, held := "2", ""
			heldBody := "ONE\ntwo\nthree\nfour\nfive\n"
			if scenario == "large-unsaved-edit" {
				heldBody += strings.Repeat("x", maxHostFileBytes)
			}
			switch scenario {
			case "re-sign":
				private("source", "private")
				request()
				localFixtureGit(t, host, "commit", "-q", "--amend", "-m", "the same tree under a new name", "--only")
				want["outside"], commits = "", "1"
			case "same-file":
				private("source", "private")
				private("shared", "one\ntwo\nthree\nfour\nFIVE\n")
				request()
				outside("outside", "concurrent")
				putHostFile(t, host, "shared", "ONE\ntwo\nthree\nfour\nfive\n", 0644)
				localFixtureGit(t, host, "commit", "-qm", "top of shared", "--only", "shared")
				want["shared"], commits = "ONE\ntwo\nthree\nfour\nFIVE\n", "4"
			case "same-file-live":
				// The person's edit reached the session before it edited
				// the file, and the session's save reached the project.
				putHostFile(t, host, "shared", "ONE\ntwo\nthree\nfour\nfive\n", 0644)
				awaitSource(t, work, "shared", "ONE\ntwo\nthree\nfour\nfive\n")
				localFixtureGit(t, host, "commit", "-qm", "top of shared", "--only", "shared")
				private("shared", "ONE\ntwo\nthree\nfour\nFIVE\n")
				request()
				want["shared"], want["source"], want["outside"], commits = "ONE\ntwo\nthree\nfour\nFIVE\n", "start", "", "2"
			case "same-file-later":
				// The person commits the file with the session's first edit
				// in it, and the session edits it again.
				putHostFile(t, host, "shared", "ONE\ntwo\nthree\nfour\nfive\n", 0644)
				awaitSource(t, work, "shared", "ONE\ntwo\nthree\nfour\nfive\n")
				putHostFile(t, work, "shared", "ONE\ntwo\nthree\nfour\nFIVE\n", 0644)
				awaitSource(t, host, "shared", "ONE\ntwo\nthree\nfour\nFIVE\n")
				localFixtureGit(t, host, "commit", "-qm", "both edits", "--only", "shared")
				private("shared", "ONE\ntwo\nTHREE\nfour\nFIVE\n")
				request()
				want["shared"], want["source"], want["outside"], commits = "ONE\ntwo\nTHREE\nfour\nFIVE\n", "start", "", "2"
			case "same-file-partly":
				// The session's commit has both of the person's lines, and
				// the person commits only the first.
				putHostFile(t, host, "shared", "ONE\ntwo\nthree\nfour\nMINE\n", 0644)
				awaitSource(t, work, "shared", "ONE\ntwo\nthree\nfour\nMINE\n")
				private("shared", "ONE\ntwo\nthree\nfour\nMINE\n")
				request()
				part := filepath.Join(t.TempDir(), "part")
				putHostFile(t, filepath.Dir(part), "part", "ONE\ntwo\nthree\nfour\nfive\n", 0644)
				blob := localFixtureGit(t, host, "hash-object", "-w", part)
				localFixtureGit(t, host, "update-index", "--cacheinfo", "100644,"+blob+",shared")
				tree := localFixtureGit(t, host, "write-tree")
				localFixtureGit(t, host, "update-ref", "HEAD", localFixtureGit(t, host, "commit-tree", tree, "-p", "HEAD", "-m", "top of shared"))
				held = "partly"
			case "already-committed":
				// A live save reached the project and was committed there first.
				private("source", "private")
				request()
				outside("source", "private")
				outside("outside", "concurrent")
			case "no-commit":
				request()
				outside("outside", "concurrent")
				want["source"], commits = "start", "0"
			case "new-and-gone":
				private("source", "private")
				outside("new/folder/file", "made")
				localFixtureGit(t, host, "rm", "-q", "src/gone")
				localFixtureGit(t, host, "commit", "-qm", "gone")
				want["outside"], want["new/folder/file"], want["src/gone"], commits = "", "made", "", "3"
			case "conflict":
				private("shared", "one\ntwo\nthree\nfour\nmine\n")
				request()
				putHostFile(t, host, "shared", "one\ntwo\nthree\nfour\ntheirs\n", 0644)
				localFixtureGit(t, host, "commit", "-qm", "end of shared", "--only", "shared")
				// A box cannot make a real conflict merge by itself.
				putHostFile(t, work, ".gitattributes", "* merge=union\n", 0644)
				putHostFile(t, work, ".git/info/attributes", "* merge=union\n", 0644)
				held = "shared"
			case "moved-back":
				private("source", "private")
				localFixtureGit(t, work, "update-ref", "HEAD", "HEAD~2")
				outside("outside", "concurrent")
				held = "history"
			case "unsaved-edit", "large-unsaved-edit":
				// Moving the index under this file would make the session's
				// next commit undo the project's change.
				private("source", "private")
				putHostFile(t, work, "shared", "own"+heldBody[3:], 0644)
				putHostFile(t, host, "shared", heldBody, 0644)
				localFixtureGit(t, host, "commit", "-qm", "top of shared", "--only", "shared")
				held = "unsaved"
			case "merge-rules":
				// A Git that reads merge rules from the commits it merges
				// must not let the session's own rule hide the conflict.
				putHostFile(t, work, ".gitattributes", "* merge=union\n", 0644)
				localFixtureGit(t, work, "add", ".gitattributes")
				localFixtureGit(t, work, "commit", "-qm", "merge rules")
				private("shared", "one\ntwo\nthree\nfour\nmine\n")
				putHostFile(t, host, "shared", "one\ntwo\nthree\nfour\ntheirs\n", 0644)
				localFixtureGit(t, host, "commit", "-qm", "end of shared", "--only", "shared")
				held = "rules"
			case "stop-then-commit":
				// The session's own Git ran on the half-moved checkout.
				// The old plan must not lock it.
				private("source", "private")
				request()
				outside("outside", "concurrent")
				want["source"], commits = "more", "3"
			default:
				private("source", "private")
				request()
				outside("outside", "concurrent")
			}
			if !e.CheckpointDue(ctx) {
				t.Fatal("a moved project branch did not ask for a checkpoint")
			}
			g, err := e.Stop(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			moved := localFixtureGit(t, host, "rev-parse", "HEAD")
			step, stopped := strings.CutPrefix(scenario, "stop-at-")
			if scenario == "stop-then-commit" {
				step, stopped = "follow-index", true
			}
			if stopped {
				// A stop at any point leaves a checkout that opens again
				// and finishes the same move.
				hostFilePublishStep = func(at string, _ *os.File, _ string) error {
					if at == step {
						return errors.New("stopped at " + at)
					}
					return nil
				}
				err := publish(g)
				hostFilePublishStep = nil
				if err == nil || !strings.Contains(err.Error(), "stopped at "+step) {
					t.Fatalf("the follow did not stop: %v", err)
				}
				if err := g.Close(); err != nil {
					t.Fatal(err)
				}
				if scenario == "stop-then-commit" {
					putHostFile(t, work, "source", "more", 0644)
					localFixtureGit(t, work, "commit", "-qm", "during the follow", "--only", "source")
				}
				if e, err = OpenEditorCheckout(cfg, rt, spec, key); err != nil {
					t.Fatalf("the stopped follow left a checkout that cannot open: %v", err)
				}
				back := "HEAD~1"
				if scenario == "stop-then-commit" {
					back = "HEAD~2"
				}
				if a, b := localFixtureGit(t, work, "rev-parse", back), moved; a != b {
					t.Fatalf("reopening did not finish the follow: session on %s, project at %s", a, b)
				}
				if step == "follow-files" {
					putHostFile(t, work, "reply", "staged", 0644)
					localFixtureGit(t, work, "add", "reply")
					putHostFile(t, work, "reply", "later", 0644)
					awaitSource(t, host, "reply", "later")
					putHostFile(t, host, "reply", "answer", 0644)
					awaitSource(t, work, "reply", "answer")
					if got := localFixtureGit(t, work, "show", ":reply"); got != "staged" {
						t.Fatalf("changed the staged reply to %q", got)
					}
					localFixtureGit(t, work, "reset", "-q", "--", "reply")
				}
				if g, err = e.Stop(ctx, nil); err != nil {
					t.Fatal(err)
				}
			}
			err = publish(g)
			if held == "partly" {
				var stop *EditorGitHeld
				if !errors.As(err, &stop) || stop.Path != "shared" || !stop.TasksPending {
					t.Fatalf("expected the session to keep its Git changes, got %v", err)
				}
				if got := localFixtureGit(t, host, "rev-parse", "HEAD"); got != moved || len(completed) != 0 {
					t.Fatalf("committed the rest of the person's edit in %s", got)
				}
				assertSource(t, host, "shared", "ONE\ntwo\nthree\nfour\nMINE\n")
				if err := g.Close(); err != nil {
					t.Fatal(err)
				}
				// The person commits the rest after a restart, and the work arrives.
				localFixtureGit(t, host, "commit", "-qm", "rest of shared", "--only", "shared")
				if e, err = OpenEditorCheckout(cfg, rt, spec, key); err != nil {
					t.Fatal(err)
				}
				if g, err = e.Stop(ctx, nil); err != nil {
					t.Fatal(err)
				}
				if err := publish(g); err != nil || len(completed) != 1 {
					t.Fatalf("still held: %v, completed %v", err, completed)
				}
				if err := g.Close(); err != nil {
					t.Fatal(err)
				}
				return
			}
			if held != "" {
				var stop *SessionFollowHeld
				if !errors.As(err, &stop) || !stop.Rebase || !errors.Is(err, errHostBranchMoved) || held == "shared" && (stop.Path != "shared" || !stop.TasksPending) || held == "unsaved" && stop.Path != "shared" || held == "rules" && stop.Path != ".gitattributes" && stop.Path != "shared" {
					t.Fatalf("expected the session to wait for a rebase, got %v", err)
				}
				if got := localFixtureGit(t, host, "rev-parse", "HEAD"); got != moved || len(completed) != 0 {
					t.Fatalf("replaced the concurrent commit %s with %s", moved, got)
				}
				if got := localFixtureGit(t, work, "rev-parse", SessionProjectRef); got != moved {
					t.Fatalf("the session cannot see the project commit: %s", got)
				}
				if err := g.Close(); err != nil {
					t.Fatal(err)
				}
				// The hold is quiet until something changes, and the session keeps working.
				e, err = OpenEditorCheckout(cfg, rt, spec, key)
				if err != nil {
					t.Fatal(err)
				}
				if e.CheckpointDue(ctx) {
					t.Fatal("an unchanged hold asked for another checkpoint")
				}
				if held == "unsaved" {
					putHostFile(t, work, "unrelated", "fine", 0644)
					awaitSource(t, host, "unrelated", "fine")
					if e.CheckpointDue(ctx) {
						t.Fatal("unrelated file woke a held checkpoint")
					}
					putHostFile(t, work, "shared", heldBody, 0644)
					if !e.CheckpointDue(ctx) {
						t.Fatal("resolving the unsaved file did not wake the checkpoint")
					}
				}
				if held != "shared" {
					if g, err = e.Stop(ctx, nil); err != nil {
						t.Fatal(err)
					}
					if err := g.Close(); err != nil {
						t.Fatal(err)
					}
					return
				}
				assertSource(t, work, "shared", "one\ntwo\nthree\nfour\nmine\n")
				if err := os.Remove(filepath.Join(work, ".gitattributes")); err != nil {
					t.Fatal(err)
				}
				// The agent rebases its commit onto the project's and keeps its own line.
				resolved := localFixtureGit(t, work, "commit-tree", "HEAD^{tree}", "-p", SessionProjectRef, "-m", "resolved")
				localFixtureGit(t, work, "update-ref", "HEAD", resolved)
				if !e.CheckpointDue(ctx) {
					t.Fatal("the resolved session did not ask for a checkpoint")
				}
				g, err = e.Stop(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				if err := publish(g); err != nil {
					t.Fatalf("the rebased session did not publish: %v", err)
				}
				assertSource(t, host, "shared", "one\ntwo\nthree\nfour\nmine\n")
				if err := g.Close(); err != nil {
					t.Fatal(err)
				}
				return
			}
			if err != nil {
				t.Fatalf("a moved project branch stopped publication: %v", err)
			}
			if scenario != "new-and-gone" && len(completed) != 1 {
				t.Fatalf("the pending task was not completed: %v", completed)
			}
			if got := localFixtureGit(t, host, "merge-base", "--is-ancestor", moved, "HEAD"); got != "" {
				t.Fatal(got)
			}
			if got := localFixtureGit(t, host, "rev-list", "--count", "HEAD~"+commits+"..HEAD"); got != commits {
				t.Fatalf("unexpected history: %s", localFixtureGit(t, host, "log", "--oneline"))
			}
			for name, body := range want {
				assertSource(t, host, name, body)
				assertSource(t, work, name, body)
				if got := localFixtureGit(t, host, "diff", "--name-only", "HEAD", "--", name); got != "" {
					t.Fatalf("%s is not committed in the project", name)
				}
			}
			if a, b := localFixtureGit(t, host, "rev-parse", "HEAD"), localFixtureGit(t, work, "rev-parse", "HEAD"); a != b {
				t.Fatalf("the session is at %s, the project at %s", b, a)
			}
			if got := localFixtureGit(t, work, "status", "--porcelain", "--untracked-files=no"); got != localFixtureGit(t, host, "status", "--porcelain", "--untracked-files=no") {
				t.Fatalf("the session sees other changes than the project: %q", got)
			}
			if err := g.Close(); err != nil {
				t.Fatal(err)
			}
			// The same checkout keeps working and publishing afterwards,
			// also when the project moves before its agent starts again.
			outside("between", "turns")
			outside("src/check.sh", "new helper")
			e, err = OpenEditorCheckout(cfg, rt, spec, key)
			if err != nil {
				t.Fatalf("could not reopen the checkout after the project moved: %v", err)
			}
			assertSource(t, work, "between", "turns")
			assertSource(t, work, "src/check.sh", "new helper")
			if a, b := localFixtureGit(t, host, "rev-parse", "HEAD"), localFixtureGit(t, work, "rev-parse", "HEAD"); a != b {
				t.Fatalf("the reopened session is at %s, the project at %s", b, a)
			}
			if e.CheckpointDue(ctx) {
				t.Fatal("the followed session still has something to publish")
			}
			private("source", "again")
			outside("later", "more")
			g, err = e.Stop(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := publish(g); err != nil {
				t.Fatalf("the second follow failed: %v", err)
			}
			assertSource(t, host, "source", "again")
			assertSource(t, work, "later", "more")
			if err := g.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// The person can change what the project shares while a session has work to
// publish. All of it that both rules permit still arrives.
func TestEditorSessionPublishesWhenSharingChanges(t *testing.T) {
	for _, scenario := range []string{"unrelated", "withheld", "only withheld", "shared later", "folder"} {
		t.Run(scenario, func(t *testing.T) {
			cfg, rt, spec := editorFixture(t)
			ctx, host := t.Context(), spec.Repo
			folder := scenario == "folder"
			putHostFile(t, host, "docs/plan", "start", 0644)
			if scenario == "shared later" {
				putHostFile(t, host, ".coopignore", "docs/late\n", 0644)
			}
			if folder {
				if err := os.RemoveAll(filepath.Join(host, ".git")); err != nil {
					t.Fatal(err)
				}
			} else {
				localFixtureGit(t, host, "add", "docs/plan")
				localFixtureGit(t, host, "commit", "-qm", "plan", "--only", "docs/plan")
			}
			e, err := OpenEditorCheckout(cfg, rt, spec, "")
			if err != nil {
				t.Fatal(err)
			}
			work, key := e.Workspace(), e.Key()
			git := func(args ...string) string { return localFixtureGit(t, work, args...) }
			rules, withheld := "unrelated\n", []string(nil)
			var heads []string
			commit := func(files ...string) {
				t.Helper()
				if folder {
					return
				}
				git(append([]string{"add", "-f"}, files...)...)
				git(append([]string{"commit", "-qm", "session " + files[0], "--only"}, files...)...)
				heads = append(heads, git("rev-parse", "HEAD"))
			}
			if scenario != "only withheld" {
				putHostFile(t, work, "source", "done", 0644)
				putHostFile(t, work, "docs/plan", "shared before", 0644)
				awaitSource(t, host, "source", "done")
				awaitSource(t, host, "docs/plan", "shared before")
				commit("source", "docs/plan")
			}
			switch scenario {
			case "withheld", "only withheld":
				putHostFile(t, work, "docs/plan", "later", 0644)
				awaitSource(t, host, "docs/plan", "later")
				commit("docs/plan")
				putHostFile(t, work, "docs/plan", "staged", 0644)
				awaitSource(t, host, "docs/plan", "staged")
				git("add", "docs/plan")
				rules, withheld = "docs/plan\n", []string{"docs/plan"}
			case "shared later":
				putHostFile(t, work, "docs/late", "from the box", 0644)
				commit("docs/late")
				rules, withheld = "src/check.sh\n", []string{"docs/late"}
			}
			var requests []string
			for _, head := range heads {
				requests = append(requests, fmt.Sprintf(`{"Head":%q,"Root":"queue"}`, head))
			}
			if !folder {
				putHostFile(t, e.g.draft.edits.stage.Name(), sessionTasksFile, "["+strings.Join(requests, ",")+"]", 0600)
			}
			putHostFile(t, host, ".coopignore", rules, 0644)
			if changed, err := e.PolicyChanged(ctx); err != nil || !changed {
				t.Fatalf("the rules did not change: %t %v", changed, err)
			}
			var before string
			if !folder {
				before = localFixtureGit(t, host, "rev-parse", "HEAD")
			}
			g, err := e.Stop(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			g.ChangeSharing()
			completed := 0
			err = g.PublishSession(WithSessionCompletions(ctx, func(repo, tip string, _ []string, request json.RawMessage) error {
				var task struct{ Head string }
				if err := json.Unmarshal(request, &task); err != nil {
					return err
				}
				cmd := exec.Command("git", "-C", repo, "merge-base", "--is-ancestor", task.Head, tip)
				if cmd.Run() == nil {
					completed++
				}
				return nil
			}))
			if err != nil {
				t.Fatalf("the session's work did not arrive: %v", err)
			}
			result := g.SharingResult()
			got, other := result.Hidden, result.Added
			if scenario == "shared later" {
				got, other = other, got
			}
			if !slices.Equal(got, withheld) || len(other) != 0 {
				t.Fatalf("withheld %q and %q, want %q", got, other, withheld)
			}
			if want := scenario != "only withheld" && !folder; result.Published != want {
				t.Fatalf("published %t, want %t", result.Published, want)
			}
			var lost []string
			for _, task := range result.Tasks {
				lost = append(lost, fmt.Sprint(task.Withheld, task.Dropped))
			}
			if want := map[string][]string{"withheld": {"[docs/plan] false", "[docs/plan] true"}, "only withheld": {"[docs/plan] true"}, "shared later": {"[docs/late] true"}}[scenario]; !slices.Equal(lost, want) {
				t.Fatalf("tasks that lost files: %q, want %q", lost, want)
			}
			show := func(name string) string {
				out, _ := exec.Command("git", "-C", host, "show", "HEAD:"+name).Output()
				return string(out)
			}
			switch scenario {
			case "unrelated":
				if show("source") != "done" || show("docs/plan") != "shared before" || completed != 1 {
					t.Fatalf("lost the commit: %q %q, %d tasks", show("source"), show("docs/plan"), completed)
				}
			case "withheld":
				if show("source") != "done" || show("docs/plan") != "start" || completed != 1 {
					t.Fatalf("got %q and %q, %d tasks", show("source"), show("docs/plan"), completed)
				}
				if got := localFixtureGit(t, host, "rev-list", "--count", before+"..HEAD"); got != "1" {
					t.Fatalf("%s commits arrived", got)
				}
			case "only withheld":
				if got := localFixtureGit(t, host, "rev-parse", "HEAD"); got != before || completed != 0 {
					t.Fatalf("published %s, %d tasks", got, completed)
				}
			case "shared later":
				if show("source") != "done" || show("docs/late") != "" || completed != 1 {
					t.Fatalf("got %q and %q, %d tasks", show("source"), show("docs/late"), completed)
				}
				assertSource(t, host, "docs/late", "")
			case "folder":
				assertSource(t, host, "source", "done")
			}
			if len(withheld) != 0 {
				if got := git("rev-parse", result.Originals); got != heads[len(heads)-1] {
					t.Fatalf("the session's own commits are not kept: %s", got)
				}
				if withheld[0] == "docs/plan" {
					if got := localFixtureGit(t, host, "show", ":docs/plan"); got != "start" {
						t.Fatalf("staged %q in the project", got)
					}
					assertSource(t, work, "docs/plan", "staged")
				} else {
					assertSource(t, work, "docs/late", "from the box")
				}
			}
			if err := g.Close(); err != nil {
				t.Fatal(err)
			}
			if _, err := OpenEditorCheckout(cfg, rt, spec, key); err == nil || !strings.Contains(err.Error(), "sharing rules changed") {
				t.Fatalf("lent a checkout with files the project stopped sharing: %v", err)
			}
		})
	}
}

// A rewritten commit keeps its text encoding and loses its signature. The
// commits from an earlier sharing change stay reachable after a later one.
func TestEditorSessionKeepsOriginalCommitsPerSharingChange(t *testing.T) {
	cfg, rt, spec := editorFixture(t)
	ctx, host := t.Context(), spec.Repo
	putHostFile(t, host, "docs/plan", "start", 0644)
	localFixtureGit(t, host, "add", "docs/plan")
	localFixtureGit(t, host, "commit", "-qm", "plan", "--only", "docs/plan")
	var originals, refs []string
	key, work := "", ""
	for i, body := range []string{"one", "two"} {
		e, err := OpenEditorCheckout(cfg, rt, spec, key)
		if err != nil {
			t.Fatal(err)
		}
		key, work = e.Key(), e.Workspace()
		git := func(args ...string) string { return localFixtureGit(t, work, args...) }
		for _, name := range []string{"source", "docs/plan"} {
			putHostFile(t, work, name, body, 0644)
			awaitSource(t, host, name, body)
		}
		git("commit", "-qm", body, "--only", "source", "docs/plan")
		object := git("cat-file", "commit", "HEAD")
		header, message, _ := strings.Cut(object, "\n\n")
		file := filepath.Join(t.TempDir(), "commit")
		signed := header + "\nencoding ISO-8859-1\ngpgsig -----BEGIN SSH SIGNATURE-----\n U1NI\n -----END SSH SIGNATURE-----\n\n" + message + "\n"
		if err := os.WriteFile(file, []byte(signed), 0600); err != nil {
			t.Fatal(err)
		}
		tip := git("hash-object", "-w", "-t", "commit", file)
		git("update-ref", "HEAD", tip)
		originals = append(originals, tip)
		putHostFile(t, host, ".coopignore", "docs/plan\n", 0644)
		g, err := e.Stop(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		g.ChangeSharing()
		if err := g.PublishSession(ctx); err != nil {
			t.Fatalf("round %d: %v", i, err)
		}
		result := g.SharingResult()
		refs = append(refs, result.Originals)
		published := localFixtureGit(t, host, "cat-file", "commit", "HEAD")
		if result.Unsigned != 1 || strings.Contains(published, "gpgsig") || !strings.Contains(published, "\nencoding ISO-8859-1\n\n"+body) {
			t.Fatalf("%d signatures removed from\n%s", result.Unsigned, published)
		}
		if err := g.Close(); err != nil {
			t.Fatal(err)
		}
		// Sharing the file again lets the same checkout open once more.
		if err := os.Remove(filepath.Join(host, ".coopignore")); err != nil {
			t.Fatal(err)
		}
	}
	for i, ref := range refs {
		if got := localFixtureGit(t, work, "rev-parse", ref); got != originals[i] {
			t.Fatalf("round %d: %s is %s, not %s", i, ref, got, originals[i])
		}
	}
}

// A conflict with the project's new commit cannot be resolved in a checkout
// that the new sharing rules keep closed. The person gets the commits
// without the hidden file, and settles the conflict in the project.
func TestSharingChangeOffersConflictingCommits(t *testing.T) {
	cfg, rt, spec := editorFixture(t)
	ctx, host := t.Context(), spec.Repo
	putHostFile(t, host, "docs/plan", "start", 0644)
	localFixtureGit(t, host, "add", "docs/plan")
	localFixtureGit(t, host, "commit", "-qm", "plan", "--only", "docs/plan", "source")
	e, err := OpenEditorCheckout(cfg, rt, spec, "")
	if err != nil {
		t.Fatal(err)
	}
	work, key := e.Workspace(), e.Key()
	g, err := e.Stop(ctx, nil) // no live save from here on
	if err != nil {
		t.Fatal(err)
	}
	private := func(body string, names ...string) {
		t.Helper()
		for _, name := range names {
			putHostFile(t, work, name, body, 0644)
		}
		localFixtureGit(t, work, "add", "--", names[0])
		localFixtureGit(t, work, append([]string{"commit", "-qm", body, "--only"}, names...)...)
	}
	private("hidden plan", "docs/plan", "source")
	private("mine", "source")
	private("{}", ".claude/settings.json", "source")
	tip := localFixtureGit(t, work, "rev-parse", "HEAD")
	putHostFile(t, host, "source", "theirs", 0644)
	localFixtureGit(t, host, "commit", "-qm", "theirs", "--only", "source")
	putHostFile(t, host, ".coopignore", "docs/plan\n", 0644)
	g.ChangeSharing()
	err = g.PublishSession(ctx)
	var held *SessionFollowHeld
	if !errors.As(err, &held) || held.Path != "source" {
		t.Fatalf("published over a conflict: %v", err)
	}
	if err := g.OfferCommits(ctx); err != nil {
		t.Fatal(err)
	}
	result := g.SharingResult()
	offer := result.Offer
	if offer == nil || result.Published || !slices.Equal(result.Hidden, []string{"docs/plan"}) || offer.Merges || !slices.Equal(offer.Review, []string{".claude/settings.json"}) {
		t.Fatalf("offered %+v", result)
	}
	if err := g.PublishSession(ctx); err == nil {
		t.Fatal("published commits that were offered")
	}
	if got := localFixtureGit(t, work, "rev-parse", "HEAD", result.Originals); got != tip+"\n"+tip {
		t.Fatalf("moved the session's own branch: %s", got)
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	// The box can write the private checkout, so nothing is read there later.
	objects, aside := filepath.Join(work, ".git", "objects"), filepath.Join(work, ".git", "aside")
	if err := os.Rename(objects, aside); err != nil {
		t.Fatal(err)
	}
	if got := localFixtureGit(t, host, "for-each-ref", "--format=%(objectname)", shareableRefs); got != offer.Tip {
		t.Fatalf("the project keeps %q", got)
	}
	localFixtureGit(t, host, "tag", "saved", offer.Tip)
	if got := localFixtureGit(t, host, "log", "--format=%s", offer.Base+"..saved"); got != "{}\nmine\nhidden plan" {
		t.Fatalf("commits: %s", got)
	}
	if got := localFixtureGit(t, host, "log", "-p", "--format=", offer.Base+"..saved", "--", "docs"); got != "" {
		t.Fatalf("a commit has the hidden file: %s", got)
	}
	if got := localFixtureGit(t, host, "show", "saved:source"); got != "{}" {
		t.Fatalf("source %q", got)
	}
	if err := os.Rename(aside, objects); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenEditorCheckout(cfg, rt, spec, key); !errors.Is(err, errSharingChanged) {
		t.Fatalf("the old checkout opened: %v", err)
	}

	// The thread's notice can be lost, so the checkout names them too, until
	// the project has them or the person discards it.
	listed := func(want ...SharedCommits) {
		t.Helper()
		rows, err := SavedCheckouts(host)
		if err != nil || len(rows) != 1 || len(rows[0].Offers) != len(want) || len(want) != 0 && !reflect.DeepEqual(rows[0].Offers, want) {
			t.Fatalf("saved checkouts: %+v %v", rows, err)
		}
	}
	listed(*offer)
	theirs := localFixtureGit(t, host, "rev-parse", "HEAD")
	localFixtureGit(t, host, "update-ref", "HEAD", offer.Tip)
	listed()
	localFixtureGit(t, host, "update-ref", "HEAD", theirs)
	listed(*offer)
	if _, err := DiscardSavedCheckout(host, key, func(bool) error { return os.ErrPermission }); err == nil {
		t.Fatal("discarded without a confirmation")
	}
	listed(*offer)
	if _, err := DiscardSavedCheckout(host, key, func(bool) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if got := localFixtureGit(t, host, "for-each-ref", shareableRefs); got != "" {
		t.Fatalf("the project still keeps %s", got)
	}
}

// Git alone applies offered commits, so they must pass what a publication
// checks: also a commit that a later one hides.
func TestSharingChangeRefusesUnsafeCommits(t *testing.T) {
	for scenario, want := range map[string]string{
		"link": "type change", "module": "type change", "changed link": "type change",
		"case duplicate": "two spellings", "both new": "two spellings", "oversized": "comparison limit", "nested store": "private session",
	} {
		t.Run(scenario, func(t *testing.T) {
			cfg, rt, spec := editorFixture(t)
			ctx, host := t.Context(), spec.Repo
			if scenario == "changed link" {
				if err := os.Symlink("source", filepath.Join(host, "notes")); err != nil {
					t.Fatal(err)
				}
				localFixtureGit(t, host, "add", "notes")
				localFixtureGit(t, host, "commit", "-qm", "link", "--only", "notes")
			}
			if scenario == "nested store" {
				putHostFile(t, host, "nested/file", "own", 0644)
				localFixtureGit(t, filepath.Join(host, "nested"), "init", "-q")
			}
			e, err := OpenEditorCheckout(cfg, rt, spec, "")
			if err != nil {
				t.Fatal(err)
			}
			work := e.Workspace()
			g, err := e.Stop(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := g.Close(); err != nil {
					t.Error(err)
				}
			}()
			target := filepath.Join(t.TempDir(), "target")
			body := "/home/person/.ssh/id_rsa"
			if scenario == "oversized" {
				body = strings.Repeat("x", maxHostFileBytes+1)
			}
			if err := os.WriteFile(target, []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			blob, head := localFixtureGit(t, work, "hash-object", "-w", "--no-filters", target), localFixtureGit(t, work, "rev-parse", "HEAD")
			entries := map[string][]string{
				"link": {"120000," + blob + ",notes"}, "changed link": {"120000," + blob + ",notes"}, "module": {"160000," + head + ",notes"},
				"case duplicate": {"100644," + blob + ",Source"}, "both new": {"100644," + blob + ",notes", "100644," + blob + ",Notes"},
				"oversized": {"100644," + blob + ",.claude/settings.json"}, "nested store": {"100644," + blob + ",nested/file"},
			}[scenario]
			// Commit trees directly: a folding disk cannot hold two spellings.
			index := filepath.Join(t.TempDir(), "index")
			commit := func(parent string, entries ...string) string {
				t.Helper()
				git := func(args ...string) string {
					cmd := exec.Command("git", append([]string{"-C", work, "-c", "core.ignorecase=false", "-c", "user.name=a", "-c", "user.email=a@example.org"}, args...)...)
					cmd.Env = append(os.Environ(), "GIT_INDEX_FILE="+index, "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_SYSTEM="+os.DevNull)
					out, err := cmd.CombinedOutput()
					if err != nil {
						t.Fatalf("%v: %v %s", args, err, out)
					}
					return strings.TrimSpace(string(out))
				}
				git("read-tree", head)
				for _, entry := range entries {
					git("update-index", "--add", "--cacheinfo", entry)
				}
				return git("commit-tree", "-p", parent, "-m", "private", git("write-tree"))
			}
			small := filepath.Join(t.TempDir(), "small")
			if err := os.WriteFile(small, []byte("mine"), 0600); err != nil {
				t.Fatal(err)
			}
			mine := "100644," + localFixtureGit(t, work, "hash-object", "-w", "--no-filters", small) + ",source"
			tip := commit(commit(head, append(entries, mine)...), mine) // the last commit takes it back
			localFixtureGit(t, work, "update-ref", "HEAD", tip)
			putHostFile(t, host, "source", "theirs", 0644)
			localFixtureGit(t, host, "commit", "-qm", "theirs", "--only", "source")
			putHostFile(t, host, ".coopignore", "docs/plan\n", 0644)
			before := localFixtureGit(t, host, "for-each-ref")
			g.ChangeSharing()
			if err := g.PublishSession(ctx); err == nil {
				t.Fatal("published it")
			}
			if err := g.OfferCommits(ctx); err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("offered: %v", err)
			}
			if result := g.SharingResult(); result.Offer != nil || localFixtureGit(t, host, "for-each-ref") != before {
				t.Fatalf("the project got the commits: %+v", result.Offer)
			}
			if err := g.PublishSession(ctx); err == nil {
				t.Fatal("published it later")
			}
		})
	}
}

func TestCarriedHeaders(t *testing.T) {
	const people = "author a <a> 1 +0000\ncommitter c <c> 1 +0000"
	for name, tc := range map[string]struct {
		extra, want string
		signed      bool
	}{
		"plain":             {"", people, false},
		"encoding":          {"\nencoding KOI8-R", people + "\nencoding KOI8-R", false},
		"signature first":   {"\ngpgsig A\n B\n \n C\nencoding KOI8-R", people + "\nencoding KOI8-R", true},
		"sha256 signature":  {"\ngpgsig-sha256 A\n B", people, true},
		"merged tag":        {"\nmergetag object abc\n type commit", "", false},
		"tag and signature": {"\ngpgsig A\n B\nmergetag object abc", "", false},
		"stray line":        {"\nencoding KOI8-R\n B", "", false},
	} {
		t.Run(name, func(t *testing.T) {
			header, body, signed, err := carriedHeaders([]byte("tree t\nparent p\n"+people+tc.extra+"\n\nsubject\n\ntext\n"), 1)
			if tc.want == "" {
				if err == nil {
					t.Fatalf("carried %q", header)
				}
				return
			}
			if err != nil || string(header) != tc.want || signed != tc.signed || string(body) != "subject\n\ntext\n" {
				t.Fatalf("%q %q %t %v", header, body, signed, err)
			}
		})
	}
}

func TestEditorCheckoutBetweenTurns(t *testing.T) {
	t.Run("local", func(t *testing.T) { testEditorTurns(t, false) })
	t.Run("fork", func(t *testing.T) { testEditorTurns(t, true) })
}
func testEditorTurns(t *testing.T, fork bool) {
	cfg, rt, spec := editorFixture(t)
	if fork {
		spec, _ = forkSessionFixture(t)
		spec.ActivityKind, spec.ActivitySession, spec.Workdir = forkspace.ExecutionForkACP, "acp-session", spec.Repo
	}
	ctx := t.Context()
	e, err := OpenEditorCheckout(cfg, rt, spec, "")
	if err != nil {
		t.Fatal(err)
	}
	work, key := e.Workspace(), e.Key()
	putHostFile(t, work, "source", "live", 0644)
	if e.CheckpointDue(ctx) {
		t.Fatal("plain save triggered a restart")
	}
	localFixtureGit(t, work, "commit", "-qm", "update", "--only", "source")
	if !e.CheckpointDue(ctx) {
		t.Fatal("missed commit")
	}
	publish := func(review bool) string {
		t.Helper()
		g, err := e.Stop(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := g.Close(); err != nil {
				t.Error(err)
			}
		}()
		err = g.PublishSession(ctx)
		if !review {
			if err != nil {
				t.Fatal(err)
			}
			return ""
		}
		if !errors.Is(err, ErrSessionApproval) {
			t.Fatal(err)
		}
		request, err := g.EditorReviewID()
		if err != nil {
			t.Fatal(err)
		}
		return request
	}
	resume := func() {
		t.Helper()
		e, err = OpenEditorCheckout(cfg, rt, spec, key)
		if err != nil {
			t.Fatal(err)
		}
		if work != e.Workspace() || e.CheckpointDue(ctx) {
			t.Fatal("failed to refresh baseline")
		}
	}
	publish(false)
	resume()
	assertSource(t, spec.Repo, "source", "live")
	const file = ".claude/settings.json"
	putHostFile(t, work, file, `{"env":{"COOP_TEST":"on"}}`, 0644)
	if !e.CheckpointDue(ctx) {
		t.Fatal("missed startup edit")
	}
	request := publish(true)
	if !EditorReviewPending(spec.Repo, request) {
		t.Fatal("lost approval")
	}
	if _, err := OpenEditorCheckout(cfg, rt, spec, key); !errors.Is(err, ErrPendingSession) {
		t.Fatalf("reopened before approval: %v", err)
	}
	groups, err := ReviewApprovalGroups(cfg, spec.Repo)
	if err != nil || len(groups) != 1 {
		t.Fatalf("review: %v", err)
	}
	putHostFile(t, spec.Repo, "outside", "from host", 0644)
	signed := false
	ctx = WithSessionSigning(ctx, func(repo string, _ SessionCommits) {
		signed = true
		if other, err := lockDraft(repo, forkspace.Identity{}, workerAssignment{session: &sessionBinding{Key: key}}); err == nil {
			other.close()
			t.Fatal("lost checkout before signing")
		}
	})
	if _, err = groups[0].Publish(ctx); err != nil {
		t.Fatal(err)
	}
	if signed == fork || EditorReviewPending(spec.Repo, request) {
		t.Fatal("stuck on approval")
	}
	resume()
	assertSource(t, work, "outside", "from host")
	putHostFile(t, work, file, "{}", 0644)
	request = publish(true)
	groups, err = ReviewApprovalGroups(cfg, spec.Repo)
	if err != nil || len(groups) != 1 {
		t.Fatalf("second review: %v", err)
	}
	if _, err := groups[0].Dismiss(ctx); err != nil || EditorReviewPending(spec.Repo, request) {
		t.Fatalf("decline: %v", err)
	}
	resume()
	putHostFile(t, work, "source", "after approval", 0644)
	if e.CheckpointDue(ctx) {
		t.Fatal("asked again after decline")
	}
	putHostFile(t, work, file, `{"env":{"COOP_TEST":"on"}}`, 0644)
	publish(false)
	assertSource(t, spec.Repo, "source", "after approval")
}

func TestForkEditorCheckout(t *testing.T) {
	cfg, rt, _ := editorFixture(t)
	spec, id := forkSessionFixture(t)
	spec.ActivityKind, spec.ActivitySession, spec.Workdir = forkspace.ExecutionForkACP, "acp-session", spec.Repo
	editor, err := OpenEditorCheckout(cfg, rt, spec, "")
	if err != nil {
		t.Fatal(err)
	}
	service := editor.ServiceSpec(RunSpec{SupervisorID: "session"})
	if service.Repo != editor.Workspace() || service.ActivityRepo != spec.ActivityRepo || service.ForkName != id.Name || service.PolicyRepo != spec.Repo || service.ForkGeneration != string(id.Generation) || service.ActivityKind != spec.ActivityKind {
		t.Fatal("wrong editor service binding")
	}
	lease, err := editor.Lend()
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	wrong := spec
	wrong.ForkGeneration = "replacement"
	if g, _, err := AttachEditorCheckout(cfg, rt, wrong, editor.Key(), lease); err == nil {
		g.Close()
		t.Fatal("lent to another generation")
	}
	g, run, err := AttachEditorCheckout(cfg, rt, spec, editor.Key(), lease)
	if err != nil {
		t.Fatal(err)
	}
	putHostFile(t, run.Repo, "source", "from editor", 0644)
	localFixtureGit(t, run.Repo, "commit", "--only", "-qm", "editor change", "--", "source")
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}
	stopped, err := editor.Stop(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer stopped.Close()
	if err := stopped.PublishSession(t.Context()); err != nil {
		t.Fatal(err)
	}
	assertSource(t, spec.Repo, "source", "from editor")
	assertSource(t, spec.ActivityRepo, "source", "start")
}

// The host commits after sessionBase and before the private copy pins its refs.
func TestEditorCheckoutConcurrentCommit(t *testing.T) {
	for _, test := range []string{"same branch", "other branch", "same tip", "index locked", "pinned shell"} {
		t.Run(test, func(t *testing.T) {
			cfg, rt, spec := editorFixture(t)
			base, err := sessionBase(spec.Ctx, spec.Repo)
			if err != nil {
				t.Fatal(err)
			}
			if test == "other branch" || test == "same tip" {
				localFixtureGit(t, spec.Repo, "checkout", "-qb", "different")
			}
			if test == "pinned shell" {
				spec.ActivityKind = forkspace.ExecutionInteractive
			}
			putHostFile(t, spec.Repo, "source", "new host content", 0644)
			if test != "same tip" {
				localFixtureGit(t, spec.Repo, "commit", "-qm", "advance", "--only", "source")
			}
			tip := localFixtureGit(t, spec.Repo, "rev-parse", "HEAD")
			if test == "index locked" {
				putHostFile(t, spec.Repo, ".git/index.lock", "busy", 0600)
			}
			key := "0123456789abcdef0123456789abcdef"
			binding := &sessionBinding{Key: key, Kind: spec.ActivityKind, Session: spec.ActivitySession, Queues: []string{}}
			g, _, saved, err := openSessionDraft(cfg, rt, spec, SessionCheckpoint{Key: key, Base: base.Head}, binding, base)
			if g != nil {
				defer g.Close()
			}
			if test == "same branch" {
				joined := errors.Join(forkspace.CheckoutMoved{Head: tip}, os.ErrPermission)
				if movedEditorTip(spec, base, joined) != "" {
					t.Fatal("a second error was ignored")
				}
				if err != nil {
					t.Fatal(err)
				}
				if saved.Base != tip || localFixtureGit(t, g.dir, "rev-parse", "HEAD") != tip {
					t.Fatal("stale checkout")
				}
				assertSource(t, g.dir, "source", "new host content")
			} else if err == nil {
				t.Fatal("changed assignment accepted")
			}
			files, err := os.ReadDir(filepath.Join(forkspace.StateDir(spec.Repo), "local-sessions", key))
			if err != nil {
				t.Fatal(err)
			}
			for _, f := range files {
				if name := f.Name(); saved.Name == "" || name != saved.Name && name != saved.Name+"-edits" && name != workerDraftFile {
					t.Fatalf("orphaned %s", name)
				}
			}
		})
	}
}

func TestDesktopBriefRefreshDuringCheckout(t *testing.T) {
	const status = desktopBrief + "/status.md"
	for _, name := range []string{status, desktopBrief + "/conversations.json", "source"} {
		t.Run(name, func(t *testing.T) {
			cfg, rt, spec := editorFixture(t)
			host := spec.Repo
			putHostFile(t, host, name, "old", 0644)
			snap, err := captureFilesystemSnapshot(host, ignoredProfile(host), nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			root, err := os.Open(host)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			dst := filepath.Join(t.TempDir(), "copy")
			if err := snap.copyCheckoutFile(root, name, dst); err != nil {
				t.Fatal(err)
			}
			putHostFile(t, host, "refresh", "new", 0644)
			if err := os.Rename(filepath.Join(host, "refresh"), filepath.Join(host, name)); err != nil {
				t.Fatal(err)
			}
			err = snap.copyCheckoutFile(root, name, dst+"-changed")
			if name == "source" {
				if err == nil || errors.Is(err, ErrDesktopBriefChanged) {
					t.Fatalf("ordinary replacement: %v", err)
				}
				return
			}
			if err != ErrDesktopBriefChanged || snap.revalidateFull() != ErrDesktopBriefChanged {
				t.Fatalf("unrecognized refresh: %v", err)
			}
			first := errors.Join(errors.Join(err))
			calls := 0
			g, _, err := openDraftWithRetry(spec, &SessionCheckpoint{}, nil, func() (*GateCheckout, RunSpec, error) {
				calls++
				if calls == 1 {
					return nil, RunSpec{}, first
				}
				g, run, _, err := OpenSessionCheckout(cfg, rt, spec, SessionCheckpoint{})
				return g, run, err
			})
			if err != nil || calls != 2 {
				t.Fatalf("after %d attempts: %v", calls, err)
			}
			defer g.Close()
			assertSource(t, g.dir, name, "new")
		})
	}
}

func TestDesktopBriefRetryLimits(t *testing.T) {
	for _, test := range []string{"repeated refresh", "changed paths", "changed file", "saved", "canceled", "cleanup failed", "shell", "unrelated"} {
		t.Run(test, func(t *testing.T) {
			spec := RunSpec{Ctx: t.Context(), ActivityKind: forkspace.ExecutionACP}
			var checkpoint SessionCheckpoint
			failure := ErrDesktopBriefChanged
			want := 1
			switch test {
			case "repeated refresh":
				want = 2
			case "changed paths":
				failure, want = admissionChange(""), 2
			case "changed file":
				failure, want = admissionChange(".editor/build/cache"), 2
			case "saved":
				checkpoint.Name = "existing"
			case "canceled":
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				spec.Ctx = ctx
			case "cleanup failed":
				failure = errors.Join(ErrDesktopBriefChanged, os.ErrPermission)
			case "shell":
				spec.ActivityKind = forkspace.ExecutionInteractive
			case "unrelated":
				failure = os.ErrPermission
			}
			calls := 0
			_, _, err := openDraftWithRetry(spec, &checkpoint, nil, func() (*GateCheckout, RunSpec, error) {
				calls++
				return nil, RunSpec{}, errors.Join(failure)
			})
			if calls != want || !errors.Is(err, failure) || (test == "cleanup failed" && err == ErrDesktopBriefChanged) {
				t.Fatalf("after %d attempts: %v", calls, err)
			}
		})
	}
}

func TestReplayPublishedPrefix(t *testing.T) {
	repo, _, _, _ := sourcePair(t)
	git := func(args ...string) string { return localFixtureGit(t, repo, args...) }
	before := git("rev-parse", "HEAD")
	git("commit", "--allow-empty", "-qm", "already published")
	published := git("rev-parse", "HEAD")
	putHostFile(t, repo, "other", "outside", 0644)
	git("add", "other")
	git("commit", "-qm", "project")
	target := git("rev-parse", "HEAD")
	putHostFile(t, repo, "source", "session", 0644)
	git("add", "source")
	git("reset", "-q", published, "--", "other")
	private := git("-c", "i18n.commitEncoding=ISO-8859-1", "commit-tree", git("write-tree"), "-p", published, "-m", "session")
	for _, from := range []string{published, private} {
		changed := map[string]string{}
		got, err := replaySession(t.Context(), repo, before, target, from, changed)
		if err != nil {
			t.Error(err)
			continue
		}
		if from == published {
			if got != target {
				t.Fatal("duplicated the published tip")
			}
			continue
		}
		if changed[private] != got || git("rev-parse", got+"^") != target || git("show", got+":source") != "session" || git("show", got+":other") != "outside" || !strings.Contains(git("cat-file", "commit", got), "\nencoding ISO-8859-1\n") {
			t.Fatal("lost the parent, content or encoding of the private commit")
		}
	}
}

func TestEditorRecoveryAfterStop(t *testing.T) {
	cfg, rt, spec := editorFixture(t)
	editor, err := OpenEditorCheckout(cfg, rt, spec, "")
	if err != nil {
		t.Fatal(err)
	}
	held := &editor.g.draft.edits.held
	first, last := errors.New("first"), errors.New("last")
	held.mu.Lock()
	held.recovered = append(held.recovered, first)
	held.mu.Unlock()
	if got := editor.TakeRecoveredSaves(); !slices.Equal(got, []error{first}) {
		t.Error(got)
	}
	held.mu.Lock()
	held.recovered = append(held.recovered, last)
	held.mu.Unlock()
	if g, err := editor.Stop(t.Context(), nil); g != nil || !errors.Is(err, first) || !errors.Is(err, last) {
		t.Fatalf("lost recovered changes: %v", err)
	}
	if got := editor.TakeRecoveredSaves(); !slices.Equal(got, []error{last}) {
		t.Error(got)
	}
	if got := editor.TakeRecoveredSaves(); len(got) != 0 {
		t.Error(got)
	}
}
