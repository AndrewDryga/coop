package box

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func init() {
	if len(os.Args) == 2 && os.Args[1] == ServiceRelayCommand {
		if RunServiceRelay() != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
}

func waitForServiceSave(t *testing.T, repo, name, want string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		data, err := os.ReadFile(filepath.Join(repo, name))
		if err == nil && string(data) == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("service save %s = %q, %v, want %q", name, data, err, want)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestServiceSources(t *testing.T) {
	for _, mode := range []string{"git", "folder", "partial", "alias"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			repo, _, _, git := sourcePair(t)
			if mode == "folder" {
				repo = hostFilesProject(t.TempDir())
				putHostFile(t, repo, "source", "start", 0644)
			}
			putHostFile(t, repo, ".agent/tasks/README.md", "queue", 0644)
			putHostFile(t, repo, ".env", "private", 0644)
			putHostFile(t, repo, "public/initial", "seed", 0644)
			file := filepath.Join(repo, "compose.yaml")
			entry := "."
			partial := mode == "partial" || mode == "alias"
			if partial {
				entry = "./public"
			}
			if mode == "alias" {
				if err := os.Symlink("public", filepath.Join(repo, "linked")); err != nil {
					t.Fatal(err)
				}
				entry = "./linked"
			}
			data := []byte("services:\n  web:\n    image: test\n    depends_on: [db]\n    volumes: ['" + entry + ":/app', './source:/shared:ro']\n  db:\n    image: test\n    volumes: ['./public/initial:/input']\n  unused:\n    image: test\n    volumes: ['.:/app']\n")
			sources, err := writableServiceSources(repo, file, data, []string{"web"})
			if err != nil || len(sources.Files) != 1 || len(sources.Dirs) != 1 || sources.covers("source") != !partial || sources.covers("../public") {
				t.Fatalf("sources %+v %v", sources, err)
			}
			dir := hostFilesProject(t.TempDir())
			work := filepath.Join(dir, "tree")
			private, err := serviceExclusions(repo)
			if err != nil {
				t.Fatal(err)
			}
			step := func(resume bool, fn func()) {
				e, err := sources.open(ctx, repo, dir, private, resume)
				if err != nil {
					t.Fatal(err)
				}
				defer e.close()
				stop, err := e.watch(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				fn()
				if err := stop(); err != nil {
					t.Fatal(err)
				}
			}
			step(false, func() {
				for _, rel := range []string{".env", ".agent/tasks/README.md", ".vscode/tasks.json"} {
					if _, err := os.Lstat(filepath.Join(work, rel)); !os.IsNotExist(err) {
						t.Fatalf("copied %s %v", rel, err)
					}
				}
				putHostFile(t, work, "public/new", "from service", 0644)
				waitForServiceSave(t, repo, "public/new", "from service")
				putHostFile(t, work, "source", "web", 0644)
				putHostFile(t, work, ".claude/settings.json", "private", 0644)
				putHostFile(t, work, ".agent/tasks/README.md", "private", 0644)
				putHostFile(t, work, ".vscode/settings.json", "edit", 0644)
				if mode != "folder" {
					putHostFile(t, work, ".vscode/future.json", "private", 0644)
					putHostFile(t, work, "hooks/pre-commit", "private", 0644)
					localFixtureGit(t, work, "config", "service.change", "local")
				}
			})
			assertSource(t, repo, "public/new", "from service")
			assertSource(t, repo, ".agent/tasks/README.md", "queue")
			if mode != "folder" {
				assertSource(t, repo, "hooks/pre-commit", "old hook")
				assertSource(t, repo, ".vscode/future.json", "")
			}
			if partial {
				assertSource(t, repo, "source", "start")
				assertSource(t, repo, ".vscode/settings.json", "tracked")
			} else {
				assertSource(t, repo, "source", "web")
				assertSource(t, repo, ".vscode/settings.json", "edit")
			}
			putHostFile(t, repo, "public/initial", "owner", 0644)
			if mode == "git" {
				git("commit", "-qm", "host save", "--only", "--", "source")
			}
			step(true, func() {
				assertSource(t, work, "public/initial", "owner")
				putHostFile(t, work, "public/initial", "service after restart", 0644)
			})
			assertSource(t, repo, "public/initial", "service after restart")
		})
	}
}
