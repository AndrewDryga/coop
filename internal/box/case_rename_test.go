package box

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/runtime"
)

// checkRenamed asserts that both folders list the new name with this content
// and that Git sees neither a leftover old name nor another change.
func checkRenamed(t *testing.T, host, work, name, body string) {
	t.Helper()
	for _, dir := range []string{host, work} {
		assertSource(t, dir, name, body)
		if got := spelledIn(t, dir, name); got != filepath.Base(name) {
			t.Fatalf("%s lists %q", dir, got)
		}
		if got := localFixtureGit(t, dir, "ls-files", "--", ":(icase)"+name); got != name {
			t.Fatalf("the index of %s has %q", dir, got)
		}
		for _, fold := range []string{"true", "false"} {
			if got := localFixtureGit(t, dir, "-c", "core.ignorecase="+fold, "status", "--porcelain", "--untracked-files=no", "--", ":(icase)"+name); got != "" {
				t.Fatalf("status of %s with ignorecase=%s: %q", dir, fold, got)
			}
		}
	}
}

// Git records readme.md → README.md as two names of one file. A loop task
// that commits it must land.
func TestLocalWorkerPublishesACaseOnlyRename(t *testing.T) {
	for _, kind := range []string{"rename", "rename and edit", "folder", "person's edit", "person's staging", "two names"} {
		t.Run(kind, func(t *testing.T) {
			spec, _, server := localCheckoutFixture(t)
			host := spec.Repo
			if !foldsCase(filepath.Join(host, "source")) {
				t.Skip("requires a disk that folds letter case")
			}
			putHostFile(t, host, "docs/readme", "start", 0644)
			localFixtureGit(t, host, "add", "docs")
			localFixtureGit(t, host, "commit", "-qam", "clean start")
			head := localFixtureGit(t, host, "rev-parse", "HEAD")
			g, _, err := OpenLocalWorker(&config.Config{ConfigDir: t.TempDir()}, runtime.Runtime{}, spec, head, server.root)
			if err != nil {
				t.Fatal(err)
			}
			work := g.Dir()
			from, to, body := "source", "Source", "start"
			if kind == "folder" {
				from, to = "docs/readme", "Docs/readme"
				localFixtureGit(t, work, "mv", "docs", "moving")
				localFixtureGit(t, work, "mv", "moving", "Docs")
			} else {
				localFixtureGit(t, work, "mv", from, to)
			}
			if kind == "rename and edit" {
				body = "task"
				putHostFile(t, work, to, body, 0644)
				localFixtureGit(t, work, "add", "-u")
			}
			if kind == "two names" {
				blob := localFixtureGit(t, work, "rev-parse", "HEAD:source")
				localFixtureGit(t, work, "update-index", "--add", "--cacheinfo", "100644,"+blob+",new", "--cacheinfo", "100644,"+blob+",NEW")
			}
			localFixtureGit(t, work, "commit", "-qm", "rename")
			switch kind {
			case "person's edit":
				putHostFile(t, host, from, "editor", 0644)
			case "person's staging":
				putHostFile(t, host, from, "editor", 0644)
				localFixtureGit(t, host, "add", from)
			}
			before := localFixtureGit(t, host, "ls-files", "-s")
			err = g.PublishLocalWorker(t.Context(), localFixtureGit(t, work, "rev-parse", "HEAD"))
			var edit *PersonsEdit
			switch {
			case strings.HasPrefix(kind, "person"):
				if !errors.As(err, &edit) {
					t.Fatalf("landed over the person's file: %v", err)
				}
				assertSource(t, host, from, "editor")
			case kind == "two names":
				if err == nil || !strings.Contains(err.Error(), "only in letter case") {
					t.Fatalf("landed two names a folding disk cannot hold: %v", err)
				}
			default:
				if err != nil {
					t.Fatal(err)
				}
				checkRenamed(t, host, work, to, body)
				return
			}
			if localFixtureGit(t, host, "rev-parse", "HEAD") != head || localFixtureGit(t, host, "ls-files", "-s") != before || spelledIn(t, host, from) != from {
				t.Fatal("a refused commit changed the project")
			}
		})
	}
}

// The same rename in a project commit must reach a parked loop task.
func TestParkedWorkerFollowsACaseOnlyRename(t *testing.T) {
	for _, kind := range []string{"rename", "rename and edit", "staged work", "own edit", "two names"} {
		t.Run(kind, func(t *testing.T) {
			spec, _, server := localCheckoutFixture(t)
			host, cfg := spec.Repo, &config.Config{ConfigDir: t.TempDir()}
			if !foldsCase(filepath.Join(host, "source")) {
				t.Skip("requires a disk that folds letter case")
			}
			const base = "one\ntwo\nthree\nfour\nfive\n"
			putHostFile(t, host, "readme", base, 0644)
			localFixtureGit(t, host, "add", "readme")
			localFixtureGit(t, host, "commit", "-qam", "readme")
			head := localFixtureGit(t, host, "rev-parse", "HEAD")
			open := func(base string) (*GateCheckout, error) {
				g, _, err := OpenLocalWorker(cfg, runtime.Runtime{}, spec, base, server.root)
				return g, err
			}
			g, err := open(head)
			if err != nil {
				t.Fatal(err)
			}
			work := g.Dir()
			putHostFile(t, work, "unsaved", "private", 0644)
			switch kind {
			case "staged work":
				localFixtureGit(t, work, "add", "unsaved")
			case "own edit":
				putHostFile(t, work, "readme", "one\ntwo\nthree\nfour\nmine\n", 0644)
			}
			if err := g.ParkWorker(); err != nil {
				t.Fatal(err)
			}
			localFixtureGit(t, host, "mv", "readme", "README")
			body := base
			if kind == "rename and edit" || kind == "own edit" {
				body = "project\ntwo\nthree\nfour\nfive\n"
				putHostFile(t, host, "README", body, 0644)
				localFixtureGit(t, host, "add", "-u")
			}
			if kind == "two names" {
				blob := localFixtureGit(t, host, "rev-parse", "HEAD:source")
				localFixtureGit(t, host, "update-index", "--add", "--cacheinfo", "100644,"+blob+",new", "--cacheinfo", "100644,"+blob+",NEW")
			}
			localFixtureGit(t, host, "commit", "-qm", "rename")
			tip := localFixtureGit(t, host, "rev-parse", "HEAD")
			g, err = open(tip)
			if kind == "two names" {
				if err == nil {
					t.Fatal("followed two names a folding disk cannot hold")
				}
				assertSource(t, work, "readme", base)
				assertSource(t, work, "unsaved", "private")
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			assertSource(t, work, "unsaved", "private")
			if got := localFixtureGit(t, work, "rev-parse", "HEAD"); got != tip {
				t.Fatalf("the task is at %s, the project at %s", got, tip)
			}
			if kind == "own edit" {
				assertSource(t, host, "README", body)
				assertSource(t, work, "README", "project\ntwo\nthree\nfour\nmine\n")
			} else {
				checkRenamed(t, host, work, "README", body)
			}
			localFixtureGit(t, work, "add", "-u")
			localFixtureGit(t, work, "add", "unsaved")
			localFixtureGit(t, work, "commit", "-qm", "task")
			if err := g.PublishLocalWorker(t.Context(), localFixtureGit(t, work, "rev-parse", "HEAD")); err != nil {
				t.Fatal(err)
			}
			if kind == "own edit" {
				body = "project\ntwo\nthree\nfour\nmine\n"
			}
			checkRenamed(t, host, work, "README", body)
			assertSource(t, host, "unsaved", "private")
		})
	}
}

// And an open session with commits of its own.
func TestEditorSessionFollowsACaseOnlyRename(t *testing.T) {
	const base = "one\ntwo\nthree\nfour\nfive\n"
	for _, kind := range []string{"rename", "rename and edit", "both edited", "unsaved edit", "overlapping edit", "two names"} {
		t.Run(kind, func(t *testing.T) {
			cfg, rt, spec := editorFixture(t)
			host := spec.Repo
			if !foldsCase(filepath.Join(host, "source")) {
				t.Skip("requires a disk that folds letter case")
			}
			putHostFile(t, host, "readme", base, 0644)
			localFixtureGit(t, host, "add", "readme")
			localFixtureGit(t, host, "commit", "-qam", "readme")
			e, err := OpenEditorCheckout(cfg, rt, spec, "")
			if err != nil {
				t.Fatal(err)
			}
			work := e.Workspace()
			putHostFile(t, work, "source", "private", 0644)
			if kind == "both edited" {
				putHostFile(t, work, "readme", "one\ntwo\nthree\nfour\nmine\n", 0644)
			}
			localFixtureGit(t, work, "commit", "-qam", "private")
			if kind == "unsaved edit" {
				putHostFile(t, work, "readme", "one\ntwo\nthree\nfour\nunsaved\n", 0644)
			} else if kind == "overlapping edit" {
				putHostFile(t, work, "readme", "unsaved\ntwo\nthree\nfour\nfive\n", 0644)
			}
			localFixtureGit(t, host, "mv", "readme", "README")
			body := base
			if kind != "rename" && kind != "two names" {
				body = "project\ntwo\nthree\nfour\nfive\n"
				putHostFile(t, host, "README", body, 0644)
				localFixtureGit(t, host, "add", "-u")
			}
			if kind == "two names" {
				blob := localFixtureGit(t, host, "rev-parse", "HEAD:source")
				localFixtureGit(t, host, "update-index", "--add", "--cacheinfo", "100644,"+blob+",new", "--cacheinfo", "100644,"+blob+",NEW")
			}
			localFixtureGit(t, host, "commit", "-qm", "rename")
			moved := localFixtureGit(t, host, "rev-parse", "HEAD")
			g, err := e.Stop(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			err = g.PublishSession(t.Context())
			if kind == "overlapping edit" || kind == "two names" {
				var held *SessionFollowHeld
				if kind == "overlapping edit" && !errors.As(err, &held) || err == nil {
					t.Fatalf("the session did not wait: %v", err)
				}
				if localFixtureGit(t, host, "rev-parse", "HEAD") != moved {
					t.Fatal("moved the project branch")
				}
				assertSource(t, host, "README", body)
				if kind == "overlapping edit" {
					assertSource(t, work, "readme", "unsaved\ntwo\nthree\nfour\nfive\n")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if kind == "unsaved edit" {
				// The rename and project edit landed, but the independent save
				// belongs only in the two working files, never in either index.
				blob := localFixtureGit(t, host, "rev-parse", moved+":README")
				for _, dir := range []string{host, work} {
					assertSource(t, dir, "README", "project\ntwo\nthree\nfour\nunsaved\n")
					if spelledIn(t, dir, "README") != "README" || localFixtureGit(t, dir, "ls-files", "--", ":(icase)README") != "README" {
						t.Fatalf("the rename did not land in %s", dir)
					}
					if localFixtureGit(t, dir, "rev-parse", ":README") != blob || localFixtureGit(t, dir, "rev-parse", "HEAD:README") != blob {
						t.Fatalf("the unsaved edit was staged or committed in %s", dir)
					}
				}
			} else {
				if kind == "both edited" {
					body = "project\ntwo\nthree\nfour\nmine\n"
				}
				checkRenamed(t, host, work, "README", body)
			}
			checkRenamed(t, host, work, "source", "private")
			if a, b := localFixtureGit(t, host, "rev-parse", "HEAD"), localFixtureGit(t, work, "rev-parse", "HEAD"); a != b {
				t.Fatalf("the session is at %s, the project at %s", b, a)
			}
		})
	}
}
