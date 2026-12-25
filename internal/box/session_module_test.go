package box

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

func linkedModuleRepo(t *testing.T) (string, func(...string), string) {
	t.Helper()
	repo, git := gitrepo.New(t)
	repo = realPath(t, repo)
	source, child := gitrepo.New(t)
	putHostFile(t, source, "lib.go", "package lib\n", 0644)
	child("add", "lib.go")
	child("commit", "-qm", "library")
	leaf, nested := gitrepo.New(t)
	putHostFile(t, leaf, "version", "first\n", 0644)
	nested("add", "version")
	nested("commit", "-qm", "first")
	child("-c", "protocol.file.allow=always", "submodule", "add", "-q", leaf, "nested")
	child("commit", "-qm", "with nested")
	git("-c", "protocol.file.allow=always", "submodule", "add", "-q", source, "group/lib")
	git("-C", "group/lib", "-c", "protocol.file.allow=always", "submodule", "update", "-q", "--init", "nested")
	git("commit", "-qm", "with module")
	putHostFile(t, repo, "group/lib/lib.go", "package lib\n// second\n", 0644)
	putHostFile(t, repo, "group/lib/nested/version", "second\n", 0644)
	git("-C", "group/lib/nested", "-c", "user.name=Test", "-c", "user.email=test@example.org", "commit", "-qam", "second")
	git("-C", "group/lib", "-c", "user.name=Test", "-c", "user.email=test@example.org", "commit", "-qam", "second")
	git("-C", "group/lib/nested", "checkout", "-q", "--detach", "HEAD^")
	git("add", "group/lib")
	git("commit", "-qm", "advance gitlink")
	git("-C", "group/lib", "checkout", "-q", "--detach", "HEAD^")
	const name = "settings/module"
	file := filepath.Join(repo, name)
	link := filepath.Join(repo, ".git/modules/group/lib/config.worktree")
	if err := os.Mkdir(filepath.Dir(file), 0755); err != nil {
		t.Fatal(err)
	}
	git("-C", "group/lib", "config", "include.path", "../../../../settings/common")
	putHostFile(t, repo, "settings/common", "[project]\n\tfromCommon = included\n", 0644)
	git("-C", "group/lib", "config", "extensions.worktreeConfig", "true")
	putHostFile(t, repo, name, "[project]\n\tlabel = original\n[include]\n\tpath = ../../../../settings/extra\n", 0644)
	putHostFile(t, repo, "settings/extra", "[include]\n\tpath = nested\n", 0644)
	putHostFile(t, repo, "settings/nested", "[project]\n\tfromInclude = host\n", 0644)
	if err := os.Symlink("../../../../"+name, link); err != nil {
		t.Fatal(err)
	}
	common := filepath.Join(repo, ".git/modules/group/lib/config")
	original := readFile(t, common)
	if err := os.Rename(common, filepath.Join(repo, "settings/lib-config")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../../../settings/lib-config", common); err != nil {
		t.Fatal(err)
	}
	git("-C", "group/lib", "config", "--get", "project.fromInclude", "^host$")
	return repo, git, original
}

func TestSessionLinkedModule(t *testing.T) {
	for _, scenario := range []string{"edit", "delete", "private"} {
		t.Run(scenario, func(t *testing.T) { sessionLinkedModule(t, scenario) })
	}
}

func sessionLinkedModule(t *testing.T, scenario string) {
	pinHome(t)
	repo, _, original := linkedModuleRepo(t)
	cfg := &config.Config{ConfigDir: t.TempDir(), LocalDir: t.TempDir()}
	spec := RunSpec{Ctx: t.Context(), Repo: repo, ActivityRepo: repo, ActivityKind: forkspace.ExecutionInteractive}
	g, run, saved, err := OpenSessionCheckout(cfg, runtime.Runtime{}, spec, SessionCheckpoint{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if g != nil {
			_ = g.Close()
		}
	}()
	for key, want := range map[string]string{"project.label": "original", "project.fromInclude": "host", "project.fromCommon": "included"} {
		if got := localFixtureGit(t, run.Repo, "-C", "group/lib", "config", "--get", key); got != want {
			t.Fatalf("%s: %q", key, got)
		}
	}
	localFixtureGit(t, run.Repo, "submodule", "update", "--recursive", "--init", "--no-fetch", "group/lib")
	assertSource(t, run.Repo, "group/lib/nested/version", "second\n")
	assertSource(t, repo, "group/lib/nested/version", "first\n")
	assertSource(t, repo, "settings/lib-config", original)
	putHostFile(t, run.Repo, "group/lib/lib.go", "package lib\n// staged\n", 0644)
	localFixtureGit(t, run.Repo, "-C", "group/lib", "add", "lib.go")
	const setting = "settings/module"
	before := readFile(t, filepath.Join(repo, setting))
	after := before + "\n[project]\n\tlabel = reviewed\n"
	if scenario == "delete" {
		if err := os.Remove(filepath.Join(run.Repo, setting)); err != nil {
			t.Fatal(err)
		}
	} else {
		putHostFile(t, run.Repo, setting, after, 0644)
	}
	if scenario == "private" {
		localFixtureGit(t, run.Repo, "-C", "group/lib", "config", "--worktree", "project.label", "private")
	}
	if err := g.PublishSession(t.Context()); !errors.Is(err, ErrSessionApproval) {
		t.Fatalf("publish: %v", err)
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	g = nil
	assertSource(t, repo, setting, before)
	groups, err := ReviewApprovalGroups(cfg, repo)
	if err != nil || len(groups) != 1 || len(groups[0].Changes) != 1 {
		t.Fatalf("reviews %d: %v", len(groups), err)
	}
	if _, err := groups[0].Publish(t.Context()); err != nil {
		t.Fatal(err)
	}
	if scenario == "delete" {
		if _, err := os.Stat(filepath.Join(repo, setting)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("delete: %v", err)
		}
	} else {
		assertSource(t, repo, setting, after)
	}
	g, run, _, err = OpenSessionCheckout(cfg, runtime.Runtime{}, spec, saved)
	if err != nil {
		t.Fatal(err)
	}
	if err := g.ContinueSession(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := localFixtureGit(t, run.Repo, "-C", "group/lib", "diff", "--cached", "--name-only"); got != "lib.go" {
		t.Fatalf("staging: %q", got)
	}
	if got := localFixtureGit(t, repo, "-C", "group/lib", "diff", "--cached", "--name-only"); got != "" {
		t.Fatalf("host staging: %q", got)
	}
	want := "reviewed"
	if scenario == "private" {
		want = "private"
	}
	if scenario == "delete" {
		if got := readFile(t, filepath.Join(run.Repo, "group/lib/.git/config.worktree")); got != "" {
			t.Fatalf("retained deleted settings: %q", got)
		}
		return
	}
	if got := localFixtureGit(t, run.Repo, "-C", "group/lib", "config", "--get", "project.label"); got != want {
		t.Fatalf("reviewed label: %q", got)
	}
}

func TestSessionLinkedModuleRegistration(t *testing.T) {
	pinHome(t)
	repo, _, original := linkedModuleRepo(t)
	child := filepath.Join(repo, "group/lib")
	store := filepath.Join(repo, ".git/modules/group/lib")
	check := func(t *testing.T, visible func(string) bool) {
		t.Helper()
		var settings []forkspace.ModuleSetting
		if err := forkspace.CopyWorkingModule(t.Context(), repo, repo, child, t.TempDir(), localFixtureGit(t, repo, "rev-parse", "HEAD:group/lib"), nil, visible, &settings); err == nil {
			t.Fatal("accepted hidden or unregistered module settings")
		}
	}
	check(t, func(name string) bool { return name != "settings/module" })
	open := func(string) bool { return true }
	putHostFile(t, repo, "settings/lib-config", original+"\n[core]\n\tworktree = ../elsewhere\n", 0644)
	check(t, open)
	putHostFile(t, repo, "settings/lib-config", original, 0644)
	external := t.TempDir()
	putHostFile(t, external, "config", original, 0644)
	if err := os.Remove(filepath.Join(store, "config")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(external, "config"), filepath.Join(store, "config")); err != nil {
		t.Fatal(err)
	}
	check(t, open)
}
