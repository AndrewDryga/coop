package box

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/runtime"
)

func TestServiceGitJoin(t *testing.T) {
	pinHome(t)
	repo, git := gitSettingsProject(t)
	file := filepath.Join(repo, "compose.yml")
	data := []byte("services:\n  app:\n    image: app:1\n    volumes: [.:/work]\n  db:\n    image: db:1\n    volumes: [./src:/src]\n")
	writeRepoFile(t, file, string(data))
	src := filepath.Join(repo, "src", "main")
	writeRepoFile(t, src, "old")
	git("add", "src/main")
	base := testDockerDefinition(t, repo, file, data, []string{"app"})
	label := func(service string) string {
		t.Helper()
		live := testDockerDefinition(t, repo, file, data, []string{service})
		if service == "app" && live != base {
			t.Fatal("restarted kernel service")
		}
		private, err := privateGitDefinition(t.Context(), live, repo, file, data, []string{service})
		if err != nil {
			t.Fatal(err)
		}
		return private
	}
	old, db := label("app"), label("db")
	writeRepoFile(t, src, "new")
	git("update-index", "--split-index")
	if label("app") != old {
		t.Fatal("ordinary save or split representation restarted service")
	}
	git("add", "src/main")
	staged := label("app")
	if staged == old {
		t.Fatal("missed staged change")
	}
	git("switch", "-qc", "other")
	branch := label("app")
	if branch == staged {
		t.Fatal("missed branch change")
	}
	hook := filepath.Join(repo, ".git", "hooks", "sample")
	writeRepoFile(t, hook, "one")
	first := label("app")
	writeRepoFile(t, hook, "two")
	if first == branch || label("app") == first {
		t.Fatal("missed hook content")
	}
	config := filepath.Join(repo, ".git", "config")
	before := label("app")
	writeRepoFile(t, config, readFile(t, config)+"\n[test]\n\tname=second\n")
	if label("app") == before || label("db") != db {
		t.Fatal("wrong project access changed")
	}
}

func TestServiceGitSeeds(t *testing.T) {
	pinHome(t)
	repo, git := gitSettingsProject(t)
	git("config", "test.name", "hidden")
	writeRepoFile(t, filepath.Join(repo, ".git", "hooks", "local"), "private")
	git("branch", "private")
	writeRepoFile(t, filepath.Join(repo, ".coopignore"), ".git/config\n.git/hooks/local\n.git/refs/heads/private\n")
	files := checkoutGitLeaves(repo)
	if !files.config.hidden {
		t.Fatal("missing policy")
	}
	targets := map[string]serviceGitTarget{"/repo/.git": {leaf: ".git"}}
	ctx := withShadowPlans(t.Context())
	store := &serviceGitStore{root: t.TempDir()}
	seed := func(name string) string {
		t.Helper()
		dst, err := store.seed(ctx, repo, name, nil, files, targets)
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(dst, ".git")
		if strings.Contains(readFile(t, filepath.Join(dir, "config")), "hidden") {
			t.Fatal("hidden config copied")
		}
		if _, err := os.Lstat(filepath.Join(dir, "hooks", "local")); !os.IsNotExist(err) {
			t.Fatal("private hook copied")
		}
		if _, err := os.Stat(filepath.Join(dir, "refs", "heads", "private")); !os.IsNotExist(err) {
			t.Fatal("hidden branch copied")
		}
		return dir
	}
	a := seed("one")
	writeRepoFile(t, filepath.Join(a, "hooks", "local"), "changed")
	writeRepoFile(t, filepath.Join(a, "config"), "hidden")
	if a == seed("two") || a == seed("one") {
		t.Fatal("reused service writes")
	}
	if body := readFile(t, filepath.Join(repo, ".git", "hooks", "local")); body != "private" {
		t.Fatal("changed host hooks")
	}

}

func TestServiceGitTargets(t *testing.T) {
	pinHome(t)
	repo, _ := gitSettingsProject(t)
	files := checkoutGitLeaves(repo)
	binds := []serviceGitBind{{".", "/repo", true}, {".git", "/meta", true}, {".git/hooks", "/hooks", true}, {".git/config", "/cfg", true}, {".git/config", "/grant", false}}
	targets := serviceGitTargets(repo, binds, files, []any{"/repo/.git"}, []serviceDecoy{{target: "/hooks"}})
	for _, name := range []string{"/repo/.git", "/hooks", "/grant"} {
		if _, ok := targets[name]; ok {
			t.Fatal("overrode a different mount", name)
		}
	}
	if targets["/meta"].leaf != ".git" || !targets["/cfg"].readOnly {
		t.Fatal(targets)
	}
	ctx := context.WithValue(t.Context(), isolatedServiceParentKey{}, gateMountScope{disposable: true})
	start := &serviceFilesystemStart{}
	plan := shadowPlan{gitMounts: map[string][]serviceGitBind{"probe": binds}}
	if err := start.mountServiceGit(ctx, runtime.Runtime{Name: "docker"}, repo, "", []byte("invalid: ["), nil, plan, nil); err != nil || start.git != nil {
		t.Fatal("disposable gate split Git state", err)
	}
}

func TestServiceGitRecovery(t *testing.T) {
	pinHome(t)
	repo, git := gitSettingsProject(t)
	store := &serviceGitStore{root: t.TempDir()}
	for _, kind := range []string{"clean", "commit", "staging", "unknown", "initial"} {
		t.Run(kind, func(t *testing.T) {
			source := repo
			if kind == "initial" {
				source = t.TempDir()
				if err := os.Mkdir(filepath.Join(source, ".git"), 0700); err != nil {
					t.Fatal(err)
				}
			}
			dir, err := store.seed(t.Context(), source, kind, nil, checkoutGitLeaves(source), map[string]serviceGitTarget{"/repo/.git": {leaf: ".git"}})
			if err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "initial":
				git("-C", dir, "init", "-q")
				git("-C", dir, "-c", "user.name=test", "-c", "user.email=fixture@example.org", "commit", "--allow-empty", "-qm", "first")
			case "commit":
				git("-C", dir, "commit", "-qm", "only here", "--allow-empty")
			case "staging":
				writeRepoFile(t, filepath.Join(dir, "local"), "staged")
				git("-C", dir, "add", "local")
			case "unknown":
				if err := os.Symlink(filepath.Join(repo, ".git", "HEAD"), filepath.Join(dir, ".git", "unknown")); err != nil {
					t.Fatal(err)
				}
			}
			if err := retireServiceGitDir(t.Context(), dir); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(dir); !os.IsNotExist(err) {
				t.Fatal("retired store still attached")
			}
			saved := filepath.Join(store.root, "recovery-"+strings.TrimPrefix(filepath.Base(dir), "session-"))
			if kind == "clean" {
				if _, err := os.Stat(saved); !os.IsNotExist(err) {
					t.Fatal("kept unchanged store")
				}
				return
			}
			if _, err := os.Stat(filepath.Join(saved, ".git")); !os.IsNotExist(err) {
				t.Fatal("host Git can discover a recovered service")
			}
			metadata := filepath.Join(saved, "metadata")
			if _, err := os.Stat(filepath.Join(metadata, "HEAD")); err != nil {
				t.Fatal(err)
			}
			if kind == "initial" {
				git("--git-dir="+metadata, "rev-parse", "--verify", "HEAD^{commit}")
			}
			if kind == "commit" {
				git("--git-dir="+metadata, "rev-parse", "--verify", "HEAD^")
			}
			if kind == "staging" {
				git("--git-dir="+metadata, "show", ":local")
			}
		})
	}
}
