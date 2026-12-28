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
	if _, err := editor.Stop(t.Context(), nil); !errors.Is(err, ErrHostFilesChanged) {
		t.Fatal("stopped twice")
	}
}

func TestEditorLiveSaves(t *testing.T) {
	cfg, rt, spec := editorFixture(t)
	ctx, host := t.Context(), spec.Repo
	putHostFile(t, host, ".private/first.log", "local", 0644)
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
	// Task completion waits for Git publication. The same pending request
	// must not trigger a checkpoint after every message either.
	requests := g.draft.edits.stage.Name()
	putHostFile(t, requests, sessionTasksFile, `[{"task":"first"}]`, 0600)
	var held *EditorGitHeld
	if err := g.PublishSession(ctx); !errors.As(err, &held) || held.Path != "source" || !held.TasksPending {
		t.Fatalf("expected a saved working file with Git changes held, got %v", err)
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
	defer func() { stop().Close() }()
	putHostFile(t, host, "source", "local after reconnect", 0644)
	await(work, "local after reconnect")
	putHostFile(t, work, "source", "another turn", 0644)
	await(host, "another turn")
	assertSource(t, work, log, "")
	if localFixtureGit(t, host, "show", ":source") != "my draft" || localFixtureGit(t, host, "rev-parse", "HEAD") != head {
		t.Fatal("live save changed the host index or branch")
	}
	if localFixtureGit(t, work, "show", "HEAD:source") != "polished" {
		t.Fatal("lost the private commit")
	}
	if e.CheckpointDue(ctx) {
		t.Fatal("an ordinary save would restart the adapter for the same held commit")
	}
	putHostFile(t, requests, sessionTasksFile, `[{"task":"first"},{"task":"next"}]`, 0600)
	if !e.CheckpointDue(ctx) {
		t.Fatal("missed a new task request")
	}
	putHostFile(t, requests, sessionTasksFile, `[{"task":"first"}]`, 0600)
	localFixtureGit(t, host, "restore", "--staged", "--", "source")
	if !e.CheckpointDue(ctx) {
		t.Fatal("did not reconsider the update after the host index changed")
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

func TestEditorCheckpointKeepsTheWriterWhenTheHostMoved(t *testing.T) {
	cfg, rt, spec := editorFixture(t)
	ctx := t.Context()
	e, err := OpenEditorCheckout(cfg, rt, spec, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		g, err := e.Stop(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer g.Close()
		head := localFixtureGit(t, spec.Repo, "rev-parse", "HEAD")
		if err := g.PublishSession(ctx); !errors.Is(err, errHostBranchMoved) {
			t.Fatalf("expected a moved branch to stop publication, got %v", err)
		}
		if got := localFixtureGit(t, spec.Repo, "rev-parse", "HEAD"); got != head {
			t.Fatalf("replaced the concurrent commit %s with %s", head, got)
		}
	}()
	putHostFile(t, e.Workspace(), "source", "private", 0644)
	localFixtureGit(t, e.Workspace(), "commit", "-qm", "private", "--only", "source")
	if !e.CheckpointDue(ctx) {
		t.Fatal("missed a publishable checkpoint")
	}
	putHostFile(t, spec.Repo, "outside", "concurrent", 0644)
	localFixtureGit(t, spec.Repo, "add", "outside")
	localFixtureGit(t, spec.Repo, "commit", "-qm", "other editor")
	putHostFile(t, spec.Repo, desktopBrief+"/status.md", "new status", 0644)
	if changed, err := e.PolicyChanged(ctx); err != nil || changed {
		t.Fatalf("host edits or desktop status required a refresh: %v, %v", changed, err)
	}
	if due, held := e.CheckpointStatus(ctx); due || held != 0 {
		t.Fatalf("moved branch without requests: due=%t held=%d", due, held)
	}
	putHostFile(t, e.g.draft.edits.stage.Name(), sessionTasksFile, `[{"task":"first"},{"task":"next"}]`, 0600)
	if due, held := e.CheckpointStatus(ctx); due || held != 2 {
		t.Fatalf("moved branch with two requests: due=%t held=%d", due, held)
	}
	assertSource(t, e.Workspace(), "source", "private")
	lease, err := e.Lend()
	if err != nil {
		t.Fatal(err)
	}
	lease.Close()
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
