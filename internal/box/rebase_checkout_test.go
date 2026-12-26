package box

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

func TestSessionCheckoutKeepsLinksAndStagedContent(t *testing.T) {
	host, _, _, git := sourcePair(t)
	putHostFile(t, host, "lib/file", "staged", 0644)
	if err := os.Symlink("file", filepath.Join(host, "lib", "link")); err != nil {
		t.Fatal(err)
	}
	git("add", "lib")
	putHostFile(t, host, "lib/file", "working", 0644)
	cfg := &config.Config{ConfigDir: t.TempDir(), LocalDir: t.TempDir()}
	spec := RunSpec{Ctx: t.Context(), Repo: host, ActivityRepo: host, ActivityKind: forkspace.ExecutionInteractive}
	checkout, _, _, err := OpenSessionCheckout(cfg, runtime.Runtime{}, spec, SessionCheckpoint{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := checkout.Close(); err != nil {
			t.Error(err)
		}
	}()
	if got := forkspace.GitOut(checkout.Dir(), "show", ":lib/file"); got != "staged" {
		t.Fatalf("index content = %q", got)
	}
	link := filepath.Join(checkout.Dir(), "lib", "link")
	if target, err := os.Readlink(link); err != nil || target != "file" {
		t.Fatalf("link %q: %v", target, err)
	}
	if data, err := os.ReadFile(link); err != nil || string(data) != "working" {
		t.Fatalf("worktree content %q: %v", data, err)
	}
}

func TestVisitCheckoutFiles(t *testing.T) {
	t.Run("cancellation during the last read", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		err := visitCheckoutFiles(ctx, []string{"last"}, func(string) error {
			cancel()
			return nil
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("checkout could publish after cancellation: %v", err)
		}
	})
	t.Run("a failed copy waits for its peers", func(t *testing.T) {
		failed := errors.New("copy failed")
		reading, finished := make(chan struct{}), make(chan struct{})
		release := make(chan struct{})
		err := visitCheckoutFiles(t.Context(), []string{"slow", "bad"}, func(name string) error {
			if name == "bad" {
				<-reading
				close(release)
				return failed
			}
			close(reading)
			<-release
			close(finished)
			return nil
		})
		if !errors.Is(err, failed) {
			t.Fatalf("lost copy error: %v", err)
		}
		select {
		case <-finished:
		default:
			t.Fatal("cleanup could race an unfinished copy")
		}
	})
}

func rebaseFixture(t *testing.T) (RunSpec, string) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	host, git := gitrepo.New(t)
	host, err := filepath.EvalSymlinks(host)
	if err != nil {
		t.Fatal(err)
	}
	put := func(dir, name, text string) {
		file := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(file), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(text), 0755); err != nil {
			t.Fatal(err)
		}
	}
	put(host, "source", "original")
	put(host, ".env.tracked", "tracked secret")
	put(host, ".coopignore", "invisible\n")
	put(host, "invisible", "hidden")
	put(host, ".agent/project.yaml", "box:\n  private: [dependencies]\n")
	put(host, ".gitignore", "build/\n.local\n.shared\n.agent/tasks/\ndependencies/\n")
	git("add", ".")
	git("commit", "-qm", "base")
	ws, err := forkspace.Setup(host, "beta")
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := forkspace.LockState(host, "beta")
	if err != nil {
		t.Fatal(err)
	}
	id, err := forkspace.EnsureGenerationLocked(host, "beta")
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	put(ws, ".agent/tasks/README.md", "original tasks")
	put(ws, "build/tool", "dependency")
	put(ws, ".local", "private")
	put(ws, ".shared", "approved")
	put(ws, "dependencies/external", "host data")
	if err := ReviewIgnoredFileShare(t.Context(), ws, ".shared", true, func() bool { return true }); err != nil {
		t.Fatal(err)
	}
	put(ws, ".env", "secret")
	if err := os.Link(filepath.Join(ws, ".env"), filepath.Join(ws, "alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("build/tool", filepath.Join(ws, "tool")); err != nil {
		t.Fatal(err)
	}
	queues := []string{filepath.Join(ws, ".agent/tasks")}
	return RunSpec{Ctx: t.Context(), Repo: ws, ActivityRepo: host, ActivityKind: forkspace.ExecutionForkLoop, ForkName: id.Name, ForkGeneration: string(id.Generation), ForkOwner: "test", Batch: true, LoopQueues: queues, RepoReadOnlyPaths: queues, Quiet: true}, forkspace.GitOut(ws, "rev-parse", "HEAD")
}

func TestRebaseGateCheckout(t *testing.T) {
	pinHome(t)
	spec, head := rebaseFixture(t)
	spec.Cache = true
	cfg := &config.Config{ConfigDir: t.TempDir()}
	g, attempt, err := NewRebaseGateCheckout(cfg, spec, head)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := g.Close(); err != nil {
			t.Error(err)
		}
	}()
	attempt.gateCheckout = g
	if attempt.Repo == spec.Repo || attempt.PolicyRepo != spec.Repo || attempt.Workdir != spec.Repo || attempt.LoopQueues[0] != filepath.Join(g.dir, ".agent/tasks") || attempt.RepoReadOnlyPaths[0] != spec.LoopQueues[0] {
		t.Fatal("lost original policy, workdir or queues")
	}
	roots, err := isolatedMountParents(attempt)
	if err != nil || !slices.Contains(roots, spec.ActivityRepo) || !slices.Contains(roots, spec.Repo) {
		t.Fatalf("unprotected source %v %v", roots, err)
	}
	for _, rel := range []string{".env", "alias", ".local", "invisible", ".env.tracked", "dependencies/external", forkspace.GenerationMarkerName, ".agent/tasks/README.md"} {
		if _, err := os.Lstat(filepath.Join(g.dir, rel)); !os.IsNotExist(err) {
			t.Errorf("unexpected %s: %v", rel, err)
		}
	}
	if status := forkspace.GitOut(g.dir, "status", "--porcelain", "--untracked-files=no"); status != "" {
		t.Fatalf("withheld file looks deleted: %q", status)
	}
	for _, rel := range []string{"tool", "source"} {
		file := filepath.Join(g.dir, rel)
		before, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte("change"), 0600); err != nil {
			t.Fatal(err)
		}
		if now, err := os.ReadFile(filepath.Join(spec.Repo, rel)); err != nil || string(now) != string(before) {
			t.Errorf("source %q changed: %q %v", rel, now, err)
		}
	}
	ctx := context.WithValue(t.Context(), isolatedServiceParentKey{}, attempt.gateMounts())
	view, err := captureRememberedFilesystemSnapshot(ctx, g.dir, ignoredProfile(g.dir), nil)
	if err != nil {
		t.Fatal(err)
	}
	if view.gateCheckout != nil || view.secretPaths()[".shared"] || !slices.Contains(view.shared, ".shared") {
		t.Fatal("service lost its grant or inherited foreground Git access")
	}
	if err := view.revalidateFull(); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{spec.ActivityRepo, spec.Repo} {
		data := []byte("services:\n  db:\n    volumes: ['" + dir + ":/incoming:ro']\n")
		if err := validateIsolatedServiceVolumes(ctx, runtime.Runtime{}, g.dir, filepath.Join(g.dir, "compose.yaml"), "owner", data); err == nil {
			t.Errorf("allowed service source %s", dir)
		}
	}
	mounts, err := privateFolderMounts(attempt, []string{"dependencies"}, attempt.Workdir)
	if err != nil || len(mounts) != 1 || mounts[0].Source != privateVolume(spec.Repo, "dependencies", g.identity.Generation) {
		t.Fatalf("private volume %v %v", mounts, err)
	}
	attempt.ForkGeneration = "other"
	if _, err := isolatedMountParents(attempt); err == nil {
		t.Error("accepted a different generation")
	}
}

func TestRebaseGateModules(t *testing.T) {
	pinHome(t)
	child, childGit := gitrepo.New(t)
	if err := os.WriteFile(filepath.Join(child, "file"), []byte("module"), 0644); err != nil {
		t.Fatal(err)
	}
	childGit("add", "file")
	childGit("commit", "-qm", "module")
	host, git := gitrepo.New(t)
	for _, name := range []string{"populated", "empty"} {
		git("-c", "protocol.file.allow=always", "submodule", "add", "-q", child, name)
	}
	git("commit", "-qam", "modules")
	git("submodule", "deinit", "-q", "--", "empty")
	dst := t.TempDir()
	var withheld []string
	if err := copyRebaseCheckout(t.Context(), host, dst, forkspace.GitOut(host, "rev-parse", "HEAD"), nil, nil, &withheld, &checkShares{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(dst, "empty", ".git")); !os.IsNotExist(err) {
		t.Fatalf("empty module initialized: %v", err)
	}
	if err := forkspace.ValidateIndependentGit(filepath.Join(dst, "populated")); err != nil {
		t.Fatal(err)
	}
	if got := forkspace.GitOut(filepath.Join(dst, "populated"), "show", ":file"); got != "module" {
		t.Fatalf("lost module: %q", got)
	}
}

func conflictAttemptFixture(t *testing.T) (RunSpec, string, string) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	host, git := gitrepo.New(t)
	host = realPath(t, host)
	putHostFile(t, host, "source", "base\n", 0644)
	git("add", "source")
	git("commit", "-qm", "base")
	ws, err := forkspace.Setup(host, "beta")
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := forkspace.LockState(host, "beta")
	if err != nil {
		t.Fatal(err)
	}
	id, err := forkspace.EnsureGenerationLocked(host, "beta")
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	putHostFile(t, host, "source", "parent\n", 0644)
	git("commit", "-qam", "parent")
	onto := forkspace.GitOut(host, "rev-parse", "HEAD")
	putHostFile(t, ws, "source", "fork\n", 0644)
	git("-C", ws, "-c", "user.name=Test", "-c", "user.email=test@example.org", "commit", "-qam", "fork", "-m", "Coop-Task: beta")
	head := forkspace.GitOut(ws, "rev-parse", "HEAD")
	if err := forkspace.GitFetchPinnedContext(t.Context(), host, ws, onto); err != nil {
		t.Fatal(err)
	}
	return RunSpec{Ctx: t.Context(), Repo: ws, ActivityRepo: host, ActivityKind: forkspace.ExecutionForkLoop,
		ForkName: id.Name, ForkGeneration: string(id.Generation), ForkOwner: "test", Batch: true, Quiet: true}, head, onto
}

func TestRebaseAttemptCopiesUnreferencedTarget(t *testing.T) {
	pinHome(t)
	spec, head, onto := conflictAttemptFixture(t)
	cfg := &config.Config{ConfigDir: t.TempDir()}
	for _, target := range []string{"", "main", strings.Repeat("1", len(onto))} {
		if g, _, err := NewRebaseAttemptCheckout(cfg, spec, head, target); err == nil {
			_ = g.Close()
			t.Fatalf("accepted unknown target %q", target)
		}
	}
	g, attempt, err := NewRebaseAttemptCheckout(cfg, spec, head, onto)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := g.Close(); err != nil {
			t.Error(err)
		}
	}()
	if attempt.Repo != g.Dir() || attempt.Repo == spec.Repo || forkspace.GitOut(attempt.Repo, "rev-parse", "HEAD") != head ||
		forkspace.GitOut(attempt.Repo, "rev-parse", "--verify", onto+"^{commit}") != onto {
		t.Fatal("rebase target and original branch must coexist in a separate store")
	}
}

func TestRebaseReviewNestedCommands(t *testing.T) {
	pinHome(t)
	spec, before := rebaseFixture(t)
	id := forkspace.Identity{Name: spec.ForkName, Generation: forkspace.Generation(spec.ForkGeneration)}
	_, git := gitrepo.New(t)
	ws := spec.Repo
	put := func(rel, contents string) {
		file := filepath.Join(ws, rel)
		if err := os.MkdirAll(filepath.Dir(file), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(contents), 0644); err != nil {
			t.Fatal(err)
		}
	}
	setting := "sub/.claude/settings.json"
	put(setting, `{"hooks":{"PreToolUse":[{"hooks":[{"type":"command","command":"./helper.sh"}]}]}}`)
	put("sub/helper.sh", "original\n")
	put("binary", "private binary\x00")
	git("-C", ws, "add", "--", setting, "binary")
	git("-C", ws, "-c", "user.name=Test", "-c", "user.email=test@example.org", "commit", "-qm", "candidate")
	after := forkspace.GitOut(ws, "rev-parse", "HEAD")
	git("-C", ws, "checkout", "-q", "--detach", before)
	read := func(request string) HostFilesReview {
		review, err := ReviewForkUpdate(t.Context(), spec.ActivityRepo, id, before, after, request, "", "")
		if err != nil || len(review.Changes) != 2 {
			t.Fatalf("nested review: %v %+v", err, review.Changes)
		}
		return review
	}
	group := read("first")
	if !slices.Contains(group.Changes[0].Names, "sub/helper.sh") || len(group.Changes[1].Diff) != 0 {
		t.Fatalf("wrong helper or disclosed companion: %+v", group.Changes)
	}
	if read("first").Digest() != group.Digest() || read("second").Digest() == group.Digest() {
		t.Fatal("review not bound to one request")
	}
	put("sub/helper.sh", "outside edit\n")
	if read("first").Digest() == group.Digest() {
		t.Fatal("approval survived a nested helper change")
	}
}

func TestWorkingCheckoutModules(t *testing.T) {
	pinHome(t)
	module, init := gitrepo.New(t)
	putHostFile(t, module, "file", "base", 0644)
	init("add", "file")
	init("commit", "-qm", "base")
	source, git := gitrepo.New(t)
	add := func(name string) {
		git("-c", "protocol.file.allow=always", "submodule", "add", "-q", module, name)
	}
	add("lib")
	git("commit", "-qm", "module")
	head := forkspace.GitOut(source, "rev-parse", "HEAD")
	add("staged")
	lib := filepath.Join(source, "lib")
	git("-C", "lib", "checkout", "-q", "--detach")
	putHostFile(t, lib, "file", "local", 0644)
	git("-C", "lib", "-c", "user.name=Dev", "-c", "user.email=dev@example.org", "commit", "-qam", "local")
	putHostFile(t, lib, "file", "stage", 0644)
	git("-C", "lib", "add", "file")
	putHostFile(t, lib, "file", "working", 0644)
	seed := func(dst string, from moduleSource) error {
		var withheld []string
		return copyPrivateCheckout(t.Context(), source, dst, head, nil, nil, &withheld, &checkShares{}, from)
	}
	if err := seed(t.TempDir(), pinnedModules); err == nil {
		t.Fatal("accepted different commit for a pinned check")
	}
	dst := t.TempDir()
	if err := seed(dst, workingModules); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"lib", "staged"} {
		child := filepath.Join(dst, name)
		if err := forkspace.ValidateIndependentGit(child); err != nil {
			t.Fatal(err)
		}
		if forkspace.GitOut(dst, "rev-parse", ":"+name) != forkspace.GitOut(source, "rev-parse", ":"+name) ||
			forkspace.GitOut(child, "rev-parse", "HEAD") != forkspace.GitOut(filepath.Join(source, name), "rev-parse", "HEAD") {
			t.Fatal("changed stage or HEAD of", name)
		}
	}
	copy := filepath.Join(dst, "lib")
	if got := forkspace.GitOut(copy, "show", ":file"); got != "stage" {
		t.Fatalf("lost stage: %q", got)
	}
	if got, err := os.ReadFile(filepath.Join(copy, "file")); err != nil || string(got) != "working" {
		t.Fatalf("lost work: %q %v", got, err)
	}
	if err := os.WriteFile(filepath.Join(lib, ".git"), []byte("gitdir: "+filepath.Join(module, ".git")+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := seed(t.TempDir(), workingModules); err == nil {
		t.Fatal("accepted unrelated module storage")
	}
	marker := filepath.Join(lib, ".git")
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing", marker); err != nil {
		t.Fatal(err)
	}
	if err := seed(t.TempDir(), workingModules); err == nil {
		t.Fatal("seeded a module from the parent of a dangling pointer")
	}
}

func TestForkUpdateExistingNestedCommands(t *testing.T) {
	pinHome(t)
	spec, _ := rebaseFixture(t)
	id := forkspace.Identity{Name: spec.ForkName, Generation: forkspace.Generation(spec.ForkGeneration)}
	_, git := gitrepo.New(t)
	ws := spec.Repo
	put := func(name, contents string) { writeCopyFixture(t, filepath.Join(ws, name), contents) }
	commit := func() string {
		git("-C", ws, "add", "-f", "--", "service", "tools")
		git("-C", ws, "-c", "user.name=Test", "-c", "user.email=test@example.org", "commit", "-qm", "project")
		return forkspace.GitOut(ws, "rev-parse", "HEAD")
	}
	const claude = "service/api/.claude/settings.local.json"
	const hooks = `{"hooks":{"PreToolUse":[{"hooks":[{"type":"command","command":"./tools/check.sh"}]}]}}`
	put(claude, hooks)
	put("service/api/.codex/config.toml", `notify = ["./tools/notify.sh"]
[mcp_servers.sibling]
cwd = "../tools"
command = "./script"
`)
	put("service/api/.claude/settings.json", `{"statusLine":{"command":"../tools/line.sh"}}`)
	put("other/.claude/settings.json", `{"theme":"dark"}`)
	put("service/api/.mcp.json", `{"mcpServers":{"local":{"command":"./tools/serve.sh"}}}`)
	put("tools/check.sh", "old\n")
	put("service/api/tools/check.sh", "old\n")
	put("service/api/tools/notify.sh", "old\n")
	before := commit()
	review := func(head string) HostFilesReview {
		r, err := ReviewForkUpdate(t.Context(), spec.ActivityRepo, id, before, head, "fixed", "", "")
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	put("service/api/.codex/skills/demo/SKILL.md", "a skill\n")
	put("service/api/.vscode/settings.json", "{}\n")
	unrelated := commit()
	git("-C", ws, "checkout", "-q", "--detach", before)
	if review(unrelated).Pending() {
		t.Fatal("unexpected approval for a skill or editor setting")
	}
	helpers := []string{"service/tools/line.sh", "service/tools/script", "tools/check.sh", "service/api/tools/check.sh", "service/api/tools/notify.sh", "service/api/tools/serve.sh"}
	for _, name := range helpers {
		put(name, "new\n")
	}
	after := commit()
	git("-C", ws, "checkout", "-q", "--detach", before)
	got := review(after)
	if len(got.Changes) != len(helpers) || !got.Pending() {
		t.Fatalf("missed nested command changes: %d", len(got.Changes))
	}
	for _, change := range got.Changes {
		if len(change.Diff) == 0 || !slices.Contains(helpers, change.Path) {
			t.Fatalf("missing command diff for %s", change.Path)
		}
	}
	if review(after).Digest() != got.Digest() {
		t.Fatal("unstable nested review")
	}
	put("other/.claude/settings.json", `{"theme":"light"}`)
	if review(after).Digest() != got.Digest() {
		t.Fatal("unrelated settings invalidated approval")
	}
	put(claude, hooks+"\n")
	if review(after).Digest() == got.Digest() {
		t.Fatal("approval survived changed settings")
	}
}

func TestForkUpdateSettingsBudget(t *testing.T) {
	dir := t.TempDir()
	writeCopyFixture(t, filepath.Join(dir, "config"), "original")
	var a activationInputs
	if _, err := a.read(dir, "config"); err != nil {
		t.Fatal(err)
	}
	writeCopyFixture(t, filepath.Join(dir, "config"), "different")
	data, err := a.read(dir, "config")
	if err != nil || string(data) != "original" {
		t.Fatalf("inconsistent input %s %v", data, err)
	}
	a.bytes = 16 << 20
	if _, err := a.read(dir, "config"); err != errSettingsBudget {
		t.Fatal("unbounded aliases", err)
	}
	a = activationInputs{reads: maxSettingsScopes}
	if _, err := a.read(dir, "config"); err != errSettingsBudget {
		t.Fatal("unbounded settings", err)
	}
}
