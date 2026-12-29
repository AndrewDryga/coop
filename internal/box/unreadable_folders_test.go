package box

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func lockFolder(t *testing.T, repo, name string, mode os.FileMode) func() {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root can read permission-restricted folders")
	}
	dir := filepath.Join(repo, name)
	if err := os.Chmod(dir, mode); err != nil {
		t.Fatal(err)
	}
	unlock := func() { _ = os.Chmod(dir, 0700) }
	t.Cleanup(unlock)
	return unlock
}

func linkFile(t *testing.T, repo, from, to string) {
	t.Helper()
	if err := os.Link(filepath.Join(repo, from), filepath.Join(repo, to)); err != nil {
		t.Fatal(err)
	}
}

// A database container leaves a folder only root may read. The session opens
// without it, keeps syncing and publishing, and names what it leaves out.
func TestEditorSkipsUnreadableIgnoredFolder(t *testing.T) {
	cfg, rt, spec := editorFixture(t)
	ctx, host := t.Context(), spec.Repo
	putHostFile(t, host, ".gitignore", "pgdata/\nlate/\nredis/\n", 0644)
	putHostFile(t, host, "notes", "copied from a hidden file", 0644)
	localFixtureGit(t, host, "add", ".gitignore", "notes")
	localFixtureGit(t, host, "commit", "-qm", "ignore data")
	putHostFile(t, host, "pgdata/base/.env", "hidden", 0600)
	putHostFile(t, host, "late/table", "read before", 0600)
	linkFile(t, host, "pgdata/base/.env", "untracked")
	linkFile(t, host, "notes", "pgdata/notes")
	if err := os.Symlink("pgdata/base", filepath.Join(host, "database")); err != nil {
		t.Fatal(err)
	}
	// This one lists its names, but opens none of them.
	putHostFile(t, host, "redis/dump", "rows", 0600)
	unlocks := []func(){lockFolder(t, host, "redis", 0600), lockFolder(t, host, "pgdata", 0)}
	e, err := OpenEditorCheckout(cfg, rt, spec, "")
	if err != nil {
		t.Fatalf("one unreadable ignored folder stopped the session: %v", err)
	}
	work, key := e.Workspace(), e.Key()
	for _, name := range []string{"pgdata", "redis", "untracked", "notes"} {
		if _, err := os.Lstat(filepath.Join(work, name)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the box got %s: %v", name, err)
		}
	}
	if folders, files := e.SkippedFiles(); !slices.Equal(folders, []string{"pgdata", "redis"}) || !slices.Equal(files, []string{"notes", "untracked"}) {
		t.Fatalf("named %q and %q", folders, files)
	}
	if got := localFixtureGit(t, work, "status", "--porcelain", "--", "notes"); got != "" {
		t.Fatalf("the agent sees the missing file as its own change: %s", got)
	}
	putHostFile(t, host, "untracked", "still private", 0600)
	putHostFile(t, work, "pgdata/mine", "from the box", 0644)
	putHostFile(t, work, "source", "first", 0644)
	awaitSource(t, host, "source", "first")
	// Another folder becomes unreadable while the session runs.
	unlocks = append(unlocks, lockFolder(t, host, "late", 0600))
	putHostFile(t, work, "late/table", "from the box", 0644)
	putHostFile(t, work, "source", "second", 0644)
	awaitSource(t, host, "source", "second")
	for until := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if folders, _ := e.SkippedFiles(); slices.Equal(folders, []string{"late", "pgdata", "redis"}) {
			break
		} else if time.Now().After(until) {
			t.Fatalf("named %q", folders)
		}
	}
	localFixtureGit(t, work, "commit", "-qm", "work", "--only", "source")
	if changed, err := e.PolicyChanged(ctx); err != nil || changed {
		t.Fatalf("an unreadable folder counts as a sharing change: %t %v", changed, err)
	}
	for round := range 2 {
		g, err := e.Stop(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := g.PublishSession(ctx); err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
		if err := g.Close(); err != nil {
			t.Fatal(err)
		}
		if round == 0 {
			if got := localFixtureGit(t, host, "show", "HEAD:source"); got != "second" {
				t.Fatalf("published %q", got)
			}
			if e, err = OpenEditorCheckout(cfg, rt, spec, key); err != nil {
				t.Fatalf("the checkout did not open again: %v", err)
			}
		}
	}
	assertSource(t, work, "late/table", "from the box")
	if _, err := os.Lstat(filepath.Join(work, "untracked")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the box got a withheld file later: %v", err)
	}
	putHostFile(t, work, "late/table", "read before", 0600) // else both sides changed it
	// Once the folder can be read, a file the box never got is not one it
	// deleted.
	for _, unlock := range unlocks {
		unlock()
	}
	if _, err := os.Lstat(filepath.Join(host, "pgdata/mine")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the project got a file in a folder co:op cannot read: %v", err)
	}
	for _, name := range []string{"pgdata/notes", "pgdata/base/.env"} { // a hidden file would change the sharing rules
		if err := os.Remove(filepath.Join(host, name)); err != nil {
			t.Fatal(err)
		}
	}
	if e, err = OpenEditorCheckout(cfg, rt, spec, key); err != nil {
		t.Fatal(err)
	}
	putHostFile(t, work, "source", "third", 0644)
	awaitSource(t, host, "source", "third")
	localFixtureGit(t, work, "commit", "-qm", "more work", "--only", "source")
	g, err := e.Stop(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := g.PublishSession(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"notes": "copied from a hidden file", "untracked": "still private", "redis/dump": "rows", "late/table": "read before"} {
		assertSource(t, host, name, want)
	}
	if got := localFixtureGit(t, host, "show", "HEAD:notes"); got != "copied from a hidden file" {
		t.Fatalf("the session's commit changed a file it never had: %q", got)
	}
}

// Some folders accept a new file but do not list their names, so co:op cannot
// tell what it would add to.
func TestEditorNeverWritesIntoUnreadableFolder(t *testing.T) {
	for _, later := range []bool{false, true} {
		t.Run(fmt.Sprintf("later=%t", later), func(t *testing.T) {
			cfg, rt, spec := editorFixture(t)
			host := spec.Repo
			putHostFile(t, host, ".gitignore", "drop/\n", 0644)
			putHostFile(t, host, "drop/rows", "rows", 0600)
			var unlock func()
			if !later {
				unlock = lockFolder(t, host, "drop", 0300)
			}
			e, err := OpenEditorCheckout(cfg, rt, spec, "")
			if err != nil {
				t.Fatal(err)
			}
			work := e.Workspace()
			if later {
				unlock = lockFolder(t, host, "drop", 0300)
			}
			putHostFile(t, work, "drop/mine", "from the box", 0644)
			putHostFile(t, work, "source", "saved", 0644)
			awaitSource(t, host, "source", "saved")
			g, err := e.Stop(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := g.PublishSession(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := g.Close(); err != nil {
				t.Fatal(err)
			}
			unlock()
			if _, err := os.Lstat(filepath.Join(host, "drop/mine")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("the project got the box's file: %v", err)
			}
			assertSource(t, host, "drop/rows", "rows")
		})
	}
}

// A service works on the project's real files. It must not run on part of them.
func TestServiceRefusesUnreadableFolder(t *testing.T) {
	repo, _, _, _ := sourcePair(t)
	putHostFile(t, repo, ".gitignore", "pgdata/\n", 0644)
	putHostFile(t, repo, "pgdata/rows", "rows", 0600)
	src := serviceSources{Dirs: []string{"."}}
	e, err := src.open(t.Context(), repo, hostFilesProject(t.TempDir()), nil, false)
	if err != nil {
		t.Fatal(err)
	}
	defer e.close()
	lockFolder(t, repo, "pgdata", 0)
	if _, err := e.census(t.Context()); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("a running service went on: %v", err)
	}
	if _, err := serviceExclusions(repo); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("a service started: %v", err)
	}
	other, err := src.open(t.Context(), repo, hostFilesProject(t.TempDir()), nil, false)
	if err == nil {
		other.close()
		t.Fatal("a service got a copy without the folder")
	}
}

// Two names co:op can see account for both links of a file.
func TestEditorCopiesAccountedHardLinks(t *testing.T) {
	cfg, rt, spec := editorFixture(t)
	host := spec.Repo
	putHostFile(t, host, ".gitignore", "pgdata/\n", 0644)
	putHostFile(t, host, "pgdata/rows", "rows", 0600)
	putHostFile(t, host, "twice", "both names are here", 0644)
	linkFile(t, host, "twice", "src/twice")
	lockFolder(t, host, "pgdata", 0)
	e, err := OpenEditorCheckout(cfg, rt, spec, "")
	if err != nil {
		t.Fatal(err)
	}
	assertSource(t, e.Workspace(), "twice", "both names are here")
	assertSource(t, e.Workspace(), "src/twice", "both names are here")
	if _, files := e.SkippedFiles(); len(files) != 0 {
		t.Fatalf("withheld %q", files)
	}
	g, err := e.Stop(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
}

// Only a folder that Git ignores, and that has no tracked file, is skipped.
func TestEditorRefusesOtherUnreadableFolders(t *testing.T) {
	for _, scenario := range []string{"not ignored", "tracked file", "tracked in another case", "only a file rule", "not a Git project", "later"} {
		t.Run(scenario, func(t *testing.T) {
			cfg, rt, spec := editorFixture(t)
			host := spec.Repo
			rule := "data/\n"
			switch scenario {
			case "not ignored":
				rule = "other/\n"
			case "only a file rule":
				rule = "data/*.log\n"
			}
			putHostFile(t, host, ".gitignore", rule, 0644)
			putHostFile(t, host, "data/rows", "rows", 0644)
			localFixtureGit(t, host, "add", ".gitignore")
			if scenario == "tracked file" {
				localFixtureGit(t, host, "add", "-f", "data/rows")
			}
			if scenario == "tracked in another case" {
				if !foldsCase(filepath.Join(host, "source")) {
					t.Skip("requires a disk that folds letter case")
				}
				localFixtureGit(t, host, "update-index", "--add", "--cacheinfo", "100644,"+localFixtureGit(t, host, "hash-object", "-w", "data/rows")+",Data/rows")
			}
			localFixtureGit(t, host, "commit", "-qm", "data")
			if scenario == "not a Git project" {
				if err := os.RemoveAll(filepath.Join(host, ".git")); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "later" {
				e, err := OpenEditorCheckout(cfg, rt, spec, "")
				if err != nil {
					t.Fatal(err)
				}
				putHostFile(t, host, "open/file", "x", 0644)
				awaitSource(t, e.Workspace(), "open/file", "x")
				unlock := lockFolder(t, host, "open", 0)
				if _, err := e.PolicyChanged(t.Context()); !errors.Is(err, os.ErrPermission) {
					t.Fatalf("went on without a folder that can hold project files: %v", err)
				}
				assertSource(t, e.Workspace(), "open/file", "x")
				unlock()
				g, err := e.Stop(t.Context(), nil)
				if err != nil {
					t.Fatal(err)
				}
				if err := g.Close(); err != nil {
					t.Fatal(err)
				}
				return
			}
			lockFolder(t, host, "data", 0)
			if _, err := OpenEditorCheckout(cfg, rt, spec, ""); !errors.Is(err, os.ErrPermission) {
				t.Fatalf("opened without a folder that can hold project files: %v", err)
			}
		})
	}
}

// Sync carries no file with two names, but its private copy is no change of
// the session's and must not hold up the session's commits.
func TestEditorPublishesBesideTwoNamesOfOneFile(t *testing.T) {
	cfg, rt, spec := editorFixture(t)
	ctx, host := t.Context(), spec.Repo
	putHostFile(t, host, "src/twice", "one file", 0644)
	linkFile(t, host, "src/twice", "twice")
	key := ""
	for round, body := range []string{"first", "second", "third"} {
		e, err := OpenEditorCheckout(cfg, rt, spec, key)
		if err != nil {
			t.Fatal(err)
		}
		key = e.Key()
		work := e.Workspace()
		putHostFile(t, work, "source", body, 0644)
		awaitSource(t, host, "source", body)
		localFixtureGit(t, work, "commit", "-qm", body, "--only", "source")
		if round == 1 { // the owner's own edit is no reason to hold the commit either
			putHostFile(t, host, "twice", "edited", 0644)
		}
		g, err := e.Stop(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := g.PublishSession(ctx); err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
		if err := g.Close(); err != nil {
			t.Fatal(err)
		}
		if got := localFixtureGit(t, host, "show", "HEAD:source"); got != body {
			t.Fatalf("round %d published %q", round, got)
		}
	}
	assertSource(t, host, "src/twice", "edited")

	// A change the agent made to its copy still has no way to the project.
	e, err := OpenEditorCheckout(cfg, rt, spec, key)
	if err != nil {
		t.Fatal(err)
	}
	putHostFile(t, e.Workspace(), "twice", "from the box", 0644)
	g, err := e.Stop(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := g.PublishSession(ctx); err == nil || !strings.Contains(err.Error(), "twice") {
		t.Fatalf("published beside a change it cannot carry: %v", err)
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	assertSource(t, host, "twice", "edited")
}

// The first record of such a copy is only good when the copy is still the
// project's file. One a box already wrote must be reported as its change.
func TestSourceBaselineRecordsOnlyAnUnchangedCopyOfALinkedFile(t *testing.T) {
	for _, body := range []string{"one file", "from the box"} {
		host, work, stage, _ := sourcePair(t)
		putHostFile(t, host, "src/twice", "one file", 0644)
		linkFile(t, host, "src/twice", "twice")
		seedSourcePair(t, host, work, stage)
		for _, name := range []string{"src/twice", "twice"} {
			putHostFile(t, work, name, body, 0644)
		}
		e, err := openSourceEdits(t.Context(), host, work, hostFilesProject(t.TempDir()), nil, nil, false)
		if err != nil {
			t.Fatal(err)
		}
		defer e.close()
		for _, name := range []string{"src/twice", "twice"} {
			file, ok := readWorkingSource(e.roots[1], name, false)
			if got := e.untouched(name, file); !ok || got != (body == "one file") {
				t.Errorf("copy with %q of %s: untouched %v", body, name, got)
			}
		}
	}
}

// Nobody changed the project's file, so the refusal must name what keeps the
// agent's change back, whether it was committed or not.
func TestEditorNamesTheHardLinkThatKeepsAChange(t *testing.T) {
	for _, scenario := range []string{"working file", "committed", "tracked"} {
		t.Run(scenario, func(t *testing.T) {
			cfg, rt, spec := editorFixture(t)
			ctx, host := t.Context(), spec.Repo
			putHostFile(t, host, "src/twice", "one file", 0644)
			linkFile(t, host, "src/twice", "twice")
			if scenario == "tracked" {
				localFixtureGit(t, host, "add", "twice")
				localFixtureGit(t, host, "commit", "-qm", "twice", "--only", "twice")
			}
			e, err := OpenEditorCheckout(cfg, rt, spec, "")
			if err != nil {
				t.Fatal(err)
			}
			work := e.Workspace()
			putHostFile(t, work, "twice", "from the box", 0644)
			if scenario != "working file" {
				localFixtureGit(t, work, "add", "twice")
				localFixtureGit(t, work, "commit", "-qm", "change", "--only", "twice")
			}
			g, err := e.Stop(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer g.Close()
			err = g.PublishSession(ctx)
			if err == nil || !strings.Contains(err.Error(), `"twice"`) || !strings.Contains(err.Error(), "another hard link in the project") || !strings.Contains(err.Error(), "box.private") {
				t.Errorf("refusal: %v", err)
			}
			assertSource(t, host, "src/twice", "one file")
			assertSource(t, work, "twice", "from the box")
		})
	}
}
