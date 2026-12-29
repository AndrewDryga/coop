package box

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/fsfilter"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
	"go.yaml.in/yaml/v3"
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

// A service syncs with a project that has a folder co:op cannot read, by the
// same rule as a session.
func TestServiceSkipsUnreadableIgnoredFolder(t *testing.T) {
	repo, _, _, _ := sourcePair(t)
	putHostFile(t, repo, ".gitignore", "pgdata/\n", 0644)
	putHostFile(t, repo, "pgdata/rows", "rows", 0600)
	src := serviceSources{Dirs: []string{"."}}
	e, err := src.open(t.Context(), repo, hostFilesProject(t.TempDir()), nil, false)
	if err != nil {
		t.Fatal(err)
	}
	defer e.close()
	unlock := lockFolder(t, repo, "pgdata", 0)
	if _, err := e.census(t.Context()); err != nil {
		t.Fatalf("a running service stopped: %v", err)
	}
	if excluded, err := serviceExclusions(repo); err != nil || slices.Contains(excluded, "pgdata") {
		t.Fatalf("a service did not start: %q %v", excluded, err)
	}
	dir := hostFilesProject(t.TempDir())
	other, err := src.open(t.Context(), repo, dir, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	other.close()
	if _, err := os.Lstat(filepath.Join(dir, "tree/pgdata")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the service's copy has the folder: %v", err)
	}
	unlock()
	putHostFile(t, repo, ".gitignore", "other/\n", 0644)
	lockFolder(t, repo, "pgdata", 0)
	if _, err := e.census(t.Context()); err != nil {
		t.Fatalf("the folder the service already goes without: %v", err)
	}
	if _, err := serviceExclusions(repo); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("a service started without a folder that can hold project files: %v", err)
	}
	if other, err := src.open(t.Context(), repo, hostFilesProject(t.TempDir()), nil, false); !errors.Is(err, os.ErrPermission) {
		if err == nil {
			other.close()
		}
		t.Fatalf("a service got a copy without a folder that can hold project files: %v", err)
	}
}

// unreadableProject has every kind of name a direct mount could leak: folders
// co:op cannot list, at the root and below, and visible files with a hard link
// to a hidden file in one.
func unreadableProject(t *testing.T) (string, []func()) {
	t.Helper()
	repo, _, _, git := sourcePair(t)
	putHostFile(t, repo, ".gitignore", "pgdata/\nredis/\n.cache/\n", 0644)
	putHostFile(t, repo, "pgdata/.env", "hidden", 0600)
	putHostFile(t, repo, "pgdata/base/rows", "rows", 0600)
	putHostFile(t, repo, "src/redis/dump", "rows", 0600)
	putHostFile(t, repo, ".cache/x", "x", 0600)
	putHostFile(t, repo, "docs/.coopignore", "draft\n", 0644)
	putHostFile(t, repo, ".env", "token", 0600)
	linkFile(t, repo, "pgdata/.env", "docs/notes")
	linkFile(t, repo, "docs/.coopignore", "pgdata/rules")
	linkFile(t, repo, ".env", "pgdata/env")
	git("add", "-A")
	git("commit", "-qm", "data folders")
	// The second lists its names, but opens none of them.
	return repo, []func(){lockFolder(t, repo, "pgdata", 0), lockFolder(t, repo, "src/redis", 0600), lockFolder(t, repo, ".cache", 0)}
}

func TestBoxCoversUnreadableIgnoredFolders(t *testing.T) {
	repo, unlocks := unreadableProject(t)
	plan := func() (*mountAdmission, []Mount, error) {
		a := &mountAdmission{}
		mounts, _, err := a.prepare(&config.Config{}, repo, "/work", nil)
		return a, mounts, err
	}
	a, mounts, err := plan()
	if err != nil {
		t.Fatalf("an unreadable ignored folder stopped the box: %v", err)
	}
	covers := map[string]MountKind{}
	for _, m := range mounts[1:] {
		if _, twice := covers[m.Target]; twice || !m.RO {
			t.Errorf("mount %+v", m)
		}
		covers[m.Target] = m.Kind
	}
	for target, kind := range map[string]MountKind{"/work/pgdata": DirDecoy, "/work/src/redis": DirDecoy, "/work/.cache": DirDecoy, "/work/docs/notes": Decoy, "/work/docs/.coopignore": Decoy, "/work/.env": Decoy} {
		if got, ok := covers[target]; !ok || got != kind {
			t.Errorf("%s: kind %v, %t", target, got, ok)
		}
	}
	if _, ok := covers["/work/source"]; ok {
		t.Error("an ordinary file is hidden")
	}
	if foldsCase(filepath.Join(repo, "source")) {
		i := slices.IndexFunc(mounts, func(m Mount) bool { return m.Target == "/work/docs/notes" })
		if !slices.Contains(mounts[i].Spellings, "NOTES") {
			t.Error("another spelling shows the file")
		}
	}
	if !slices.Equal(a.unreadable, []string{".cache", "pgdata", "src/redis"}) || !slices.Equal(a.unlinked, []string{"docs/.coopignore", "docs/notes"}) {
		t.Errorf("named %q and %q", a.unreadable, a.unlinked)
	}
	if err := a.revalidate(t.Context(), &config.Config{}); err != nil {
		t.Fatalf("an unchanged project: %v", err)
	}
	for _, unlock := range unlocks {
		unlock()
	}
	if err := a.revalidate(t.Context(), &config.Config{}); err == nil {
		t.Fatal("the plan survived a folder that became readable")
	}
	// Nothing of this launch hides the files once their folder can be read.
	if err := os.Remove(filepath.Join(repo, "pgdata/.env")); err != nil {
		t.Fatal(err)
	}
	if a, mounts, err = plan(); err != nil {
		t.Fatal(err)
	}
	if hidden := mountHiddenPaths(mounts, "/work"); slices.Contains(hidden, "docs/notes") || slices.Contains(hidden, "pgdata") {
		t.Errorf("still hidden: %q", hidden)
	}
	lockFolder(t, repo, "pgdata", 0)
	if err := a.revalidate(t.Context(), &config.Config{}); err == nil {
		t.Fatal("the plan survived a folder that became unreadable")
	}
}

// The whole launch gets past the folder, and says once what the box lacks.
func TestRunStartsBesideAnUnreadableIgnoredFolder(t *testing.T) {
	repo, _ := unreadableProject(t)
	recorder := filepath.Join(t.TempDir(), "calls")
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "open"}
	rt := recorderRuntime(t, recorder)
	said := captureStderr(t, func() {
		for range 2 {
			if code, err := Run(cfg, rt, RunSpec{Image: "test-box", Repo: repo, Workdir: "/workspace", Cmd: []string{"true"}, Batch: true, Ctx: t.Context()}); err != nil || code != 0 {
				t.Errorf("run = %d, %v", code, err)
			}
		}
	})
	calls, err := os.ReadFile(recorder)
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"pgdata", "src/redis", "docs/notes"} {
		if !strings.Contains(string(calls), ":/workspace/"+target+":ro") {
			t.Errorf("no cover over %s:\n%s", target, calls)
		}
	}
	if n := strings.Count(said, "run without pgdata."); n != 1 {
		t.Errorf("named the folder %d times:\n%s", n, said)
	}
}

// A package manager can link every file it installs to a store of its own.
func TestDirectMountRefusesTooManyHardLinks(t *testing.T) {
	repo, _ := unreadableProject(t)
	store := t.TempDir()
	putHostFile(t, repo, "packages/file", "x", 0644)
	for i := range maxHiddenFileCovers + 1 {
		if err := os.Link(filepath.Join(repo, "packages/file"), filepath.Join(store, fmt.Sprint(i))); err != nil {
			t.Fatal(err)
		}
		if i > 0 {
			linkFile(t, repo, "packages/file", fmt.Sprintf("packages/%d", i))
		}
	}
	if _, _, err := (&mountAdmission{}).prepare(&config.Config{}, repo, "/work", nil); err == nil || !strings.Contains(err.Error(), "hard link") {
		t.Fatalf("box: %v", err)
	}
	if _, _, _, err := serviceShadowPlan(repo, filepath.Join(repo, "compose.yml"), []byte("services: {db: {volumes: ['.:/app']}}")); err == nil || !strings.Contains(err.Error(), "hard link") {
		t.Fatalf("service: %v", err)
	}
	if _, err := ComputeMounts(repo, "/work"); err == nil || !strings.Contains(err.Error(), "hard link") {
		t.Fatalf("case review: %v", err)
	}
	// A volume of the box's own covers the whole folder.
	putHostFile(t, repo, ".agent/project.yaml", "box:\n  private: [packages]\n", 0644)
	if _, err := ComputeMounts(repo, "/work"); err != nil {
		t.Fatalf("case review with a private folder: %v", err)
	}
	a := &mountAdmission{private: []string{"packages"}}
	mounts, _, err := a.prepare(&config.Config{}, repo, "/work", nil)
	if err != nil {
		t.Fatal(err)
	}
	if hidden := mountHiddenPaths(mounts, "/work"); slices.Contains(hidden, "packages/1") || !slices.Contains(hidden, "docs/notes") {
		t.Errorf("hidden %q", hidden)
	}
	if err := a.revalidate(t.Context(), &config.Config{}); err != nil {
		t.Fatal(err)
	}
}

// Each cover is one argument of the runtime's command.
func TestDirectMountRefusesTooManyUnreadableFolders(t *testing.T) {
	repo, _, _, _ := sourcePair(t)
	putHostFile(t, repo, ".gitignore", "data/\n", 0644)
	for i := range maxHiddenFileCovers + 1 {
		name := fmt.Sprintf("many/%d/data", i)
		if err := os.MkdirAll(filepath.Join(repo, name), 0700); err != nil {
			t.Fatal(err)
		}
		lockFolder(t, repo, name, 0)
	}
	_, _, box := (&mountAdmission{}).prepare(&config.Config{}, repo, "/work", nil)
	_, review := ComputeMounts(repo, "/work")
	_, _, _, service := serviceShadowPlan(repo, filepath.Join(repo, "compose.yml"), []byte("services: {db: {volumes: ['.:/app']}}"))
	for name, err := range map[string]error{"box": box, "case review": review, "service": service} {
		if err == nil || !strings.Contains(err.Error(), "folders") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A database can make its data folder readable only by itself. In a service's
// private copy that is the service's own data: the next start goes on, and
// the service keeps the folder.
func TestServiceKeepsItsOwnUnreadableFolder(t *testing.T) {
	repo, _, _, git := sourcePair(t)
	putHostFile(t, repo, ".gitignore", "pgdata/\nmade/\n", 0644)
	git("add", ".gitignore")
	git("commit", "-qm", "ignore data")
	putHostFile(t, repo, "pgdata/base", "from the project", 0644)
	src, dir := serviceSources{Dirs: []string{"."}}, hostFilesProject(t.TempDir())
	work := filepath.Join(dir, "tree")
	run := func(resume bool, fn func()) error {
		e, err := src.open(t.Context(), repo, dir, nil, resume)
		if err != nil {
			return err
		}
		defer e.close()
		stop, err := e.watch(t.Context())
		if err != nil {
			return err
		}
		fn()
		err = stop()
		if len(e.pending) != 0 || len(e.conflicts) != 0 { // the relay would ask for a review
			t.Errorf("waiting files %v, conflicts %v", e.pending, e.conflicts)
		}
		return err
	}
	var unlocks []func()
	if err := run(false, func() {
		putHostFile(t, work, "made/rows", "rows", 0600) // the project has no such folder
		waitForServiceSave(t, repo, "made/rows", "rows")
		if err := os.RemoveAll(filepath.Join(repo, "made")); err != nil {
			t.Fatal(err)
		}
		for until := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			if _, err := os.Lstat(filepath.Join(work, "made/rows")); errors.Is(err, os.ErrNotExist) {
				break
			} else if time.Now().After(until) {
				t.Fatal("the removal did not arrive")
			}
		}
		if err := os.MkdirAll(filepath.Join(work, "made"), 0700); err != nil {
			t.Fatal(err)
		}
		// Files that nobody can read are not files the service removed.
		unlocks = append(unlocks, lockFolder(t, work, "pgdata", 0), lockFolder(t, work, "made", 0600))
		putHostFile(t, work, "source", "while running", 0644)
		waitForServiceSave(t, repo, "source", "while running")
	}); err != nil {
		t.Fatalf("a running service lost its file sync: %v", err)
	}
	capture := func() (*filesystemSnapshot, error) {
		scope := snapshotScope{service: true, shares: &checkShares{source: repo, dir: work}}
		return scope.capture(work, ignoredProfile(work), nil, nil)
	}
	s, err := capture()
	if err != nil {
		t.Fatalf("the next start: %v", err)
	}
	if hidden := s.secretPaths(); hidden["pgdata"] || hidden["made"] || len(s.emptyFolders()) != 0 {
		t.Errorf("the service lost its data: %v %v", hidden, s.emptyFolders())
	}
	if err := s.revalidate(); err != nil {
		t.Errorf("an unchanged copy: %v", err)
	}
	if err := run(true, func() {
		putHostFile(t, repo, "pgdata/base", "a later save", 0644)
		putHostFile(t, work, "source", "after a restart", 0644)
		waitForServiceSave(t, repo, "source", "after a restart")
	}); err != nil {
		t.Fatalf("the next start: %v", err)
	}
	assertSource(t, repo, "pgdata/base", "a later save")
	for _, unlock := range unlocks {
		unlock()
	}
	assertSource(t, work, "pgdata/base", "from the project")
	// An opened folder syncs again.
	if err := run(true, func() {}); err != nil {
		t.Fatal(err)
	}
	assertSource(t, work, "pgdata/base", "a later save")
	// Any other folder can hold project files the service would no longer save.
	putHostFile(t, work, "other/new", "from the service", 0644)
	putHostFile(t, work, ".git/info/exclude", "other/\n", 0644) // the service's own rule
	unlock := lockFolder(t, work, "other", 0)
	if _, err := capture(); !errors.Is(err, os.ErrPermission) {
		t.Errorf("the service decided what the project ignores: %v", err)
	}
	unlock()
	lockFolder(t, work, "src", 0)
	if _, err := capture(); !errors.Is(err, os.ErrPermission) {
		t.Errorf("rules without a project folder: %v", err)
	}
	if err := run(true, func() {}); !errors.Is(err, os.ErrPermission) {
		t.Errorf("sync without a project folder: %v", err)
	}
}

func TestDirectMountRefusesOtherUnreadableFolders(t *testing.T) {
	for _, scenario := range []string{"not ignored", "tracked file", "not a Git project"} {
		t.Run(scenario, func(t *testing.T) {
			repo, _, _, git := sourcePair(t)
			rule := "data/\n"
			if scenario == "not ignored" {
				rule = "other/\n"
			}
			putHostFile(t, repo, ".gitignore", rule, 0644)
			putHostFile(t, repo, "data/rows", "rows", 0644)
			if scenario == "tracked file" {
				git("add", "-f", "data/rows")
			}
			if scenario == "not a Git project" {
				if err := os.RemoveAll(filepath.Join(repo, ".git")); err != nil {
					t.Fatal(err)
				}
			}
			lockFolder(t, repo, "data", 0)
			if _, _, err := (&mountAdmission{}).prepare(&config.Config{}, repo, "/work", nil); !errors.Is(err, os.ErrPermission) {
				t.Errorf("box with mounts: %v", err)
			}
			if _, err := (snapshotScope{}).capture(repo, ignoredProfile(repo), nil, nil); !errors.Is(err, os.ErrPermission) {
				t.Errorf("box with kernel rules: %v", err)
			}
			if _, _, _, err := serviceShadowPlan(repo, filepath.Join(repo, "compose.yml"), []byte("services: {db: {volumes: ['.:/app']}}")); !errors.Is(err, os.ErrPermission) {
				t.Errorf("service: %v", err)
			}
		})
	}
}

func TestKernelRulesDenyUnreadableIgnoredFolders(t *testing.T) {
	repo, unlocks := unreadableProject(t)
	capture := func() *filesystemSnapshot {
		t.Helper()
		s, err := (snapshotScope{}).remembered(t.Context(), repo, ignoredProfile(repo), nil)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := capture()
	hidden := s.secretPaths()
	for _, name := range []string{"pgdata", "src/redis", ".cache", "docs/notes", "docs/.coopignore", ".env"} {
		if !hidden[name] {
			t.Errorf("the box can reach %s", name)
		}
	}
	for _, entry := range s.policy.Entries {
		if entry.Path == "pgdata" && entry.Flags != fsfilter.Secret|fsfilter.LocalFolder {
			t.Errorf("flags %b keep the runtime from mounting over the folder", entry.Flags)
		}
	}
	// The kernel denies all below a path with LocalFolder, so also a second
	// mount of a folder in it (restricted in filter.c).
	below, err := s.policy.Compile(1)
	if err != nil {
		t.Fatal(err)
	}
	only, err := fsfilter.Policy{Profile: s.policy.Profile, Entries: []fsfilter.Entry{{Path: "pgdata", Flags: fsfilter.Secret | fsfilter.LocalFolder}}}.Compile(1)
	if err != nil {
		t.Fatal(err)
	}
	for key := range only {
		if below[key]&fsfilter.LocalFolder == 0 {
			t.Error("the kernel rules let the box below pgdata")
		}
	}
	a := &filesystemAdmission{snapshots: []*filesystemSnapshot{s}}
	var folders []string
	for _, m := range a.withHiddenFileCovers([]Mount{{Kind: Bind, Source: repo, Target: "/work"}}) {
		if m.Kind == DirDecoy && m.RO {
			folders = append(folders, m.Target)
		}
	}
	if !slices.Equal(folders, []string{"/work/pgdata", "/work/src/redis"}) {
		t.Errorf("empty folders at %q", folders)
	}
	if err := s.revalidate(); err != nil {
		t.Fatalf("an unchanged project: %v", err)
	}
	for _, unlock := range unlocks {
		unlock()
	}
	if err := s.revalidate(); err == nil {
		t.Fatal("the rules survived a folder that became readable")
	}
	if err := os.Remove(filepath.Join(repo, "pgdata/.env")); err != nil {
		t.Fatal(err)
	}
	if s = capture(); s.secretPaths()["docs/notes"] || s.secretPaths()["pgdata"] {
		t.Error("still hidden once the folder can be read")
	}
	lockFolder(t, repo, "pgdata", 0)
	if err := s.revalidate(); err == nil {
		t.Fatal("the rules survived a folder that became unreadable")
	}
}

// A folder that lists its names but opens none of them is enough on its own.
func TestDirectMountCoversFolderThatOnlyListsNames(t *testing.T) {
	repo, _, _, _ := sourcePair(t)
	putHostFile(t, repo, ".gitignore", "data/\n", 0644)
	putHostFile(t, repo, "data/rows", "rows", 0644)
	lockFolder(t, repo, "data", 0600)
	mounts, _, err := (&mountAdmission{}).prepare(&config.Config{}, repo, "/work", nil)
	if err != nil || !slices.Contains(mountHiddenPaths(mounts, "/work"), "data") {
		t.Errorf("box: %q %v", mountHiddenPaths(mounts, "/work"), err)
	}
	decoys, _, _, err := serviceShadowPlan(repo, filepath.Join(repo, "compose.yml"), []byte("services: {db: {volumes: ['.:/app']}}"))
	if err != nil || !slices.ContainsFunc(decoys["db"], func(d serviceDecoy) bool { return d.dir && d.target == "/app/data" }) {
		t.Errorf("service: %+v %v", decoys["db"], err)
	}
}

// A box can take the read permission off a folder and give it back later. A
// secret someone moved into the folder must not come out readable.
func TestUnreadableFolderKeepsHiddenIdentities(t *testing.T) {
	for _, kernel := range []bool{false, true} {
		t.Run(fmt.Sprintf("kernel=%t", kernel), func(t *testing.T) {
			repo, _, _, _ := sourcePair(t)
			putHostFile(t, repo, ".gitignore", "data/\n", 0644)
			putHostFile(t, repo, ".env", "token", 0600)
			putHostFile(t, repo, "data/rows", "rows", 0600)
			launch := func() []string {
				t.Helper()
				if kernel {
					s, err := (snapshotScope{}).remembered(t.Context(), repo, ignoredProfile(repo), nil)
					if err != nil {
						t.Fatal(err)
					}
					return sortedKeys(s.secretPaths())
				}
				mounts, _, err := (&mountAdmission{}).prepare(&config.Config{}, repo, "/work", nil)
				if err != nil {
					t.Fatal(err)
				}
				return mountHiddenPaths(mounts, "/work")
			}
			launch()
			if err := os.Rename(filepath.Join(repo, ".env"), filepath.Join(repo, "data/moved")); err != nil {
				t.Fatal(err)
			}
			unlock := lockFolder(t, repo, "data", 0)
			launch()
			unlock()
			if hidden := launch(); !slices.Contains(hidden, "data/moved") {
				t.Fatalf("the secret came out: hidden %q", hidden)
			}
		})
	}
}

func TestServiceShadowCoversUnreadableIgnoredFolders(t *testing.T) {
	repo, _ := unreadableProject(t)
	t.Setenv(ServiceStateRootEnv, t.TempDir())
	file := filepath.Join(repo, "compose.yml")
	data := []byte(`services:
  app: {volumes: [".:/app", "./docs/notes:/notes:ro"]}
  db: {volumes: ["./pgdata:/var/lib/data"]}
  web: {volumes: ["./docs:/docs:ro"]}
`)
	plans := &shadowPlans{}
	decoys, hidden, _, err := plans.plan(repo, file, data)
	if err != nil {
		t.Fatalf("an unreadable ignored folder stopped the services: %v", err)
	}
	for service, want := range map[string]map[string]bool{
		"app": {"/app/pgdata": true, "/app/src/redis": true, "/app/.cache": true, "/app/docs/notes": false, "/app/docs/.coopignore": false, "/notes": false, "/app/.env": false},
		"db":  {"/var/lib/data": true},
		"web": {"/docs/notes": false, "/docs/.coopignore": false},
	} {
		for target, dir := range want {
			i := slices.IndexFunc(decoys[service], func(d serviceDecoy) bool { return d.target == target })
			if i < 0 || decoys[service][i].dir != dir || decoys[service][i].bindSource != "" {
				t.Errorf("%s has no empty cover at %s", service, target)
			}
		}
	}
	if !slices.Equal(hidden, []string{".env", "pgdata"}) {
		t.Errorf("asks to approve %q", hidden)
	}
	// An approval uncovers the folder for the service that names it, and no
	// more.
	folder, err := identifyFolder(repo, "pgdata")
	if err != nil {
		t.Fatal(err)
	}
	kept, _ := keepDecoysOutside(decoys, ServiceApproval{Paths: []string{"docs/notes"}, Folders: map[string]folderIdentity{"pgdata": folder}})
	if len(kept["db"]) != 0 || len(kept["app"]) != len(decoys["app"]) || len(kept["web"]) != len(decoys["web"]) {
		t.Errorf("covers after an approval: %v", kept)
	}
	if found := plans.lookup(repo, file, data); !slices.Equal(found.unreadable, []string{"pgdata", "src/redis"}) || !slices.Contains(found.unlinked, "docs/notes") {
		t.Errorf("named %q and %q", found.unreadable, found.unlinked)
	}
	if _, _, _, err := serviceShadowPlan(repo, file, []byte(`services: {db: {volumes: ["./pgdata/base/rows:/rows:ro"]}}`)); err == nil || !strings.Contains(err.Error(), "pgdata/base/rows") {
		t.Errorf("a service got a file from the folder: %v", err)
	}
	// Under kernel rules the same folders get their empty mount.
	volumes := []any{map[string]any{"type": "volume", "target": "/var/lib/data"}, map[string]any{"type": "volume", "target": "/other"}}
	volumes, err = withEmptyFolders(volumes, decoys["db"], []string{"pgdata", "src/redis"})
	if err != nil {
		t.Fatal(err)
	}
	last := volumes[len(volumes)-1].(map[string]any)
	if len(volumes) != 2 || last["target"] != "/var/lib/data" || last["type"] != "bind" || last["read_only"] != true {
		t.Errorf("volumes %v", volumes)
	}
}

// An approval is for one folder and not for its name. A box can move the
// approved one aside, or a folder above it, and put its own there.
func TestServiceFolderApprovalIsForOneFolder(t *testing.T) {
	for _, scenario := range []string{"unchanged", "another folder", "a parent moved", "a link", "a parent that is a link"} {
		t.Run(scenario, func(t *testing.T) {
			repo, _, _, _ := sourcePair(t)
			t.Setenv(ServiceStateRootEnv, t.TempDir())
			putHostFile(t, repo, ".gitignore", "pgdata/\naside/\n", 0644)
			putHostFile(t, repo, "data/pgdata/rows", "rows", 0600)
			body := "services: {db: {image: db, volumes: ['./data/pgdata:/data']}}\n"
			putHostFile(t, repo, "compose.yml", body, 0644)
			lockFolder(t, repo, "data/pgdata", 0311)
			file := filepath.Join(repo, "compose.yml")
			if err := serviceSecretReviewForApproval(t, repo, file).Approve(); err != nil {
				t.Fatal(err)
			}
			move := func(from, to string) {
				t.Helper()
				if err := os.Rename(filepath.Join(repo, from), filepath.Join(repo, to)); err != nil {
					t.Fatal(err)
				}
			}
			t.Cleanup(func() {
				for _, name := range []string{"data/aside", "aside/pgdata"} {
					_ = os.Chmod(filepath.Join(repo, name), 0700)
				}
			})
			recorder := filepath.Join(t.TempDir(), "calls")
			rt := serviceReviewRuntime(t, recorder)
			previous := serviceFilesystemPrepare
			t.Cleanup(func() { serviceFilesystemPrepare = previous })
			// Every swap comes after the plan of this start.
			serviceFilesystemPrepare = func(_ context.Context, _ runtime.Runtime, _, _ string, _ []byte, args, _ []string, _, _ bool) (*serviceFilesystemStart, error) {
				switch scenario {
				case "another folder":
					move("data/pgdata", "data/aside")
				case "a parent moved":
					move("data", "aside")
				case "a link":
					move("data/pgdata", "data/aside")
					putHostFile(t, repo, "other/file", "x", 0644)
					if err := os.Symlink("../other", filepath.Join(repo, "data/pgdata")); err != nil {
						t.Fatal(err)
					}
				case "a parent that is a link":
					move("data", "aside")
					if err := os.Symlink("aside", filepath.Join(repo, "data")); err != nil {
						t.Fatal(err)
					}
				}
				if scenario == "another folder" || scenario == "a parent moved" {
					putHostFile(t, repo, "data/pgdata/conf/.env", "token", 0600)
					lockFolder(t, repo, "data/pgdata", 0311)
				}
				return &serviceFilesystemStart{args: args}, nil
			}
			_, err := startServicesFileContext(t.Context(), rt, repo, file, "", "", nil, io.Discard, io.Discard, false, false, nil, nil)
			calls, readErr := os.ReadFile(recorder)
			if readErr != nil {
				t.Fatal(readErr)
			}
			up := strings.Contains(string(calls), " up ")
			if scenario == "unchanged" {
				if err != nil || !up {
					t.Fatalf("the approved folder: %v\n%s", err, calls)
				}
			} else if err == nil || !strings.Contains(err.Error(), "data/pgdata") || up {
				t.Errorf("started on it: %v\n%s", err, calls)
			}

			// The next start keeps the empty folder and asks again.
			data := []byte(body)
			opened, err := (*shadowPlans)(nil).opened(repo, file, data)
			again, reviewErr := ReviewServiceSecrets(repo, file)
			if scenario == "unchanged" {
				if err != nil || len(opened["db"]) != 1 || again != nil || reviewErr != nil {
					t.Errorf("opened %v %v, asks %+v %v", opened, err, again, reviewErr)
				}
				return
			}
			if err != nil || len(opened) != 0 {
				t.Errorf("opened %v %v", opened, err)
			}
			if scenario != "another folder" && scenario != "a parent moved" {
				return
			}
			if reviewErr != nil || again == nil || !slices.Equal(again.Paths(), []string{"data/pgdata"}) {
				t.Fatalf("asks %+v %v", again, reviewErr)
			}
			if !again.Files[0].Changed || again.Files[0].New {
				t.Errorf("does not say that the folder changed: %+v", again.Files[0])
			}
			if err := serviceSecretReviewForApproval(t, repo, file).Approve(); err != nil {
				t.Fatal(err)
			}
			if opened, err = (*shadowPlans)(nil).opened(repo, file, data); err != nil || len(opened["db"]) != 1 {
				t.Errorf("after a new yes: %v %v", opened, err)
			}
		})
	}
}

// The other name of each identity marker is co:op's own, in its state folder.
func TestOwnMarkersAreNoUnaccountedLinks(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv(ServiceStateRootEnv, t.TempDir())
	parent, git := gitrepo.New(t)
	git("commit", "--allow-empty", "-qm", "base")
	repo, _ := isolatedMountFixture(t, parent)
	state, err := NetworkStatePath()
	if err != nil {
		t.Fatal(err)
	}
	store, err := networkstate.Open(state, []string{repo})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if _, err := store.ReviewApproval(repo, egress.None, nil, nil, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := serviceApprovalAnchor(repo, true); err != nil {
		t.Fatal(err)
	}
	putHostFile(t, repo, ".gitignore", "pgdata/\n", 0644)
	putHostFile(t, repo, "pgdata/rows", "rows", 0600)
	lockFolder(t, repo, "pgdata", 0)
	check := func(when string, want ...string) {
		t.Helper()
		box := &mountAdmission{}
		// A withheld name this long cannot be covered in every letter case.
		cfg := &config.Config{AllowCaseExposedSecrets: len(want) != 0}
		if _, _, err := box.prepare(cfg, repo, "/work", nil); err != nil {
			t.Fatal(err)
		}
		plan := (&shadowPlans{}).lookup(repo, filepath.Join(repo, "compose.yml"), []byte("services: {app: {volumes: ['.:/app']}}"))
		if plan.err != nil {
			t.Fatal(plan.err)
		}
		kernel, err := (snapshotScope{}).capture(repo, ignoredProfile(repo), nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		session, err := captureSourceSnapshot(t.Context(), repo, ignoredProfile(repo))
		if err != nil {
			t.Fatal(err)
		}
		for name, got := range map[string][]string{"box with mounts": box.unlinked, "service": plan.unlinked, "kernel rules": kernel.unlinked, "session": session.unlinked} {
			if !slices.Equal(got, want) {
				t.Errorf("%s: %s goes without %q, want %q", when, name, got, want)
			}
		}
	}
	for _, name := range []string{forkspace.GenerationMarkerName, networkstate.ProjectApprovalMarker, serviceApprovalMarker} {
		info, err := os.Lstat(filepath.Join(repo, name))
		if err != nil || info.Sys().(*syscall.Stat_t).Nlink != 2 {
			t.Fatalf("%s is no real marker: %v", name, err)
		}
	}
	check("real markers")

	// A file under a marker's name proves nothing by its name or its text.
	marker := filepath.Join(repo, serviceApprovalMarker)
	body, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(t.TempDir(), "other")
	if err := os.WriteFile(other, body, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(other, marker); err != nil {
		t.Fatal(err)
	}
	check("a copy of a marker", serviceApprovalMarker)
	// One more name of a real one can be in the folder.
	if err := os.Link(filepath.Join(repo, networkstate.ProjectApprovalMarker), filepath.Join(filepath.Dir(other), "third")); err != nil {
		t.Fatal(err)
	}
	check("a third name", networkstate.ProjectApprovalMarker, serviceApprovalMarker)
}

// A disk can give a new folder the inode number of a removed one.
func TestFolderIdentityHasTheTimeItWasMade(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "data"), 0700); err != nil {
		t.Fatal(err)
	}
	made := forkspace.Created(filepath.Join(root, "data"))
	if made.IsZero() {
		t.Skip("this disk does not say when a folder was made")
	}
	if id, err := identifyFolder(root, "data"); err != nil || id.Created != made.UnixNano() || id.Inode == 0 {
		t.Fatalf("identity %+v %v", id, err)
	}
}

// A closed folder can still open the settings in it by name, and they name
// the programs that co:op protects.
func TestLaunchRefusesUnreadableAgentSettings(t *testing.T) {
	for name, make := range map[string]func(t *testing.T, repo string) string{
		".claude": func(t *testing.T, repo string) string {
			putHostFile(t, repo, ".claude/settings.json", `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"./src/check.sh"}]}]}}`, 0600)
			return ".claude"
		},
		".codex": func(t *testing.T, repo string) string {
			putHostFile(t, repo, ".codex/config.toml", "notify = ['./src/check.sh']\n", 0600)
			return ".codex"
		},
		".gemini": func(t *testing.T, repo string) string {
			putHostFile(t, repo, ".gemini/settings.json", "{}", 0600)
			return ".gemini"
		},
		"a link to the folder": func(t *testing.T, repo string) string {
			putHostFile(t, repo, "conf/claude/settings.json", "{}", 0600)
			if err := os.Symlink("conf/claude", filepath.Join(repo, ".claude")); err != nil {
				t.Fatal(err)
			}
			return "conf"
		},
		"a link to the server list": func(t *testing.T, repo string) string {
			putHostFile(t, repo, "conf/mcp.json", "{}", 0600)
			if err := os.Symlink("conf/mcp.json", filepath.Join(repo, ".mcp.json")); err != nil {
				t.Fatal(err)
			}
			return "conf"
		},
	} {
		for _, mode := range []os.FileMode{0, 0311} {
			t.Run(fmt.Sprintf("%s %o", name, mode), func(t *testing.T) {
				repo, _, _, git := sourcePair(t)
				git("rm", "-rq", ".claude")
				git("commit", "-qm", "no settings")
				putHostFile(t, repo, ".gitignore", ".claude\n.codex/\n.gemini/\nconf/\n.mcp.json\n", 0644)
				putHostFile(t, repo, "src/check.sh", "exit 0\n", 0755)
				folder := make(t, repo)
				lockFolder(t, repo, folder, mode)
				_, _, mounts := (&mountAdmission{}).prepare(&config.Config{}, repo, "/work", nil)
				_, kernel := (snapshotScope{}).capture(repo, ignoredProfile(repo), nil, nil)
				_, _, _, service := serviceShadowPlan(repo, filepath.Join(repo, "compose.yml"), []byte("services: {app: {volumes: ['.:/app']}}"))
				for at, err := range map[string]error{"mounts": mounts, "kernel rules": kernel, "service": service} {
					if !errors.Is(err, os.ErrPermission) || !strings.Contains(err.Error(), fmt.Sprintf("%q", folder)) {
						t.Errorf("%s: %v", at, err)
					}
				}
			})
		}
	}
}

// A folder can be closed to listing and still open what is in it by name.
func TestServiceNeverMountsBelowUnreadableFolder(t *testing.T) {
	repo, _ := unreadableProject(t)
	t.Setenv(ServiceStateRootEnv, t.TempDir())
	lockFolder(t, repo, "pgdata", 0311)
	if err := os.Symlink("pgdata/base", filepath.Join(repo, "ln")); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(repo, "compose.yml")
	volumes := []string{"'./pgdata/base:/rows'", "'./ln:/rows'", "'.:/app', './pgdata/base:/rows'", "'.:/app', './ln:/rows'", "'./pgdata/base/rows:/rows'", "'./pgdata/later:/rows'"}
	if foldsCase(filepath.Join(repo, "source")) {
		volumes = append(volumes, "'./PGDATA/base:/rows'", "'./PGDATA:/data'")
	}
	for _, volume := range volumes {
		if strings.Contains(volume, "later") {
			volume = "'.:/app', " + volume // alone it names nothing that exists
		}
		decoys, _, _, err := serviceShadowPlan(repo, file, []byte("services: {db: {volumes: ["+volume+"]}}"))
		if err == nil || !strings.Contains(err.Error(), "co:op cannot read its folder") {
			t.Errorf("%s: %v, covers %v", volume, err, decoys["db"])
		}
	}
	// Nothing else leads the first walk to the folder.
	alone, _, _, _ := sourcePair(t)
	putHostFile(t, alone, ".gitignore", "pgdata/\n", 0644)
	putHostFile(t, alone, "pgdata/base/rows", "rows", 0600)
	lockFolder(t, alone, "pgdata", 0311)
	if decoys, _, _, err := serviceShadowPlan(alone, filepath.Join(alone, "compose.yml"), []byte("services: {db: {volumes: ['./pgdata/base:/rows']}}")); err == nil {
		t.Errorf("the only unreadable folder: covers %v", decoys["db"])
	}
	decoys, _, _, err := serviceShadowPlan(repo, file, []byte("services: {db: {volumes: ['./pgdata:/data']}}"))
	if err != nil || len(decoys["db"]) != 1 || decoys["db"][0].target != "/data" || !decoys["db"][0].dir {
		t.Errorf("the folder itself: %v %v", decoys["db"], err)
	}
}

// The owner may give a database the unreadable folder its own volume names.
// The approval is the one for a secret file: of this exact Compose file.
func TestServiceGetsTheUnreadableFolderItNames(t *testing.T) {
	repo, _ := unreadableProject(t)
	t.Setenv(ServiceStateRootEnv, t.TempDir())
	if err := os.Remove(filepath.Join(repo, ".env")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("pgdata", filepath.Join(repo, "ln")); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(repo, "compose.yml")
	body := `services:
  app: {image: app, volumes: [".:/app:ro"]}
  db: {image: db, volumes: ["./pgdata:/data", ".:/project:ro"]}
  linked: {image: linked, volumes: ["./ln:/data"]}
`
	putHostFile(t, repo, "compose.yml", body, 0644)
	covered := func(when string, want map[string]bool) {
		t.Helper()
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		plans := &shadowPlans{}
		decoys, _, _, err := plans.plan(repo, file, data)
		if err != nil {
			t.Fatal(err)
		}
		decoys, _ = keepDecoysOutside(decoys, plans.approval(repo, file, data))
		for at, want := range want {
			service, target, _ := strings.Cut(at, " ")
			if got := slices.ContainsFunc(decoys[service], func(d serviceDecoy) bool { return d.target == target }); got != want {
				t.Errorf("%s: empty folder at %s: %t", when, at, got)
			}
		}
	}
	all := map[string]bool{"app /app/pgdata": true, "db /data": true, "db /project/pgdata": true, "linked /data": true}
	covered("before the approval", all)
	review := serviceSecretReviewForApproval(t, repo, file)
	if review == nil || len(review.Files) != 1 {
		t.Fatalf("review %+v", review)
	}
	if f := review.Files[0]; f.Path != "pgdata" || !slices.Equal(f.Folder, []ServiceFolderUse{{"db", true}}) || len(review.Blocked) != 0 || review.Images()["db"] == "" {
		t.Fatalf("asked for %+v, pins %v", review, review.Images())
	}
	if err := review.Approve(); err != nil {
		t.Fatal(err)
	}
	approved := maps.Clone(all)
	approved["db /data"] = false
	covered("after the approval", approved)
	if again, err := ReviewServiceSecrets(repo, file); err != nil || again != nil {
		t.Errorf("asks again: %+v %v", again, err)
	}

	// The start mounts the project's own folder there with the declared mode,
	// not the private copy, which lacks it.
	data := []byte(body)
	opened, err := (*shadowPlans)(nil).opened(repo, file, data)
	if err != nil || len(opened) != 1 || !slices.Equal(opened["db"], []string{"pgdata"}) {
		t.Fatalf("opened %v %v", opened, err)
	}
	view := &serviceView{serviceRelay: serviceRelay{Project: "demo"}, dir: t.TempDir(), opened: opened}
	snapshot, err := composeSourceSnapshot(repo, file, data, false, view)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Services map[string]struct{ Volumes []map[string]any }
	}
	if err := yaml.Unmarshal(snapshot, &doc); err != nil {
		t.Fatal(err)
	}
	if got := doc.Services["db"].Volumes[0]; got["source"] != serviceWorkspaceVolume || got["read_only"] != false {
		t.Errorf("the database's volume: %v", got)
	}
	if got := doc.Services["linked"].Volumes[0]; got["source"] != serviceSourceVolume {
		t.Errorf("a link writes to the project: %v", got)
	}
	sources, err := writableServiceSources(repo, file, []byte("services: {db: {volumes: ['./pgdata:/data']}}"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if sources = sources.without(opened); !sources.empty() {
		t.Errorf("still copies %+v", sources)
	}
	// Kernel rules open the folder for that service alone.
	for name, denied := range map[string]bool{"db": false, "app": true} {
		s, err := (snapshotScope{service: true, opened: opened[name]}).capture(repo, ignoredProfile(repo), nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := s.secretPaths(); got["pgdata"] != denied || !got["src/redis"] || !got["docs/notes"] {
			t.Errorf("%s: denied %v", name, got)
		}
	}
	// The box goes without it as before.
	mounts, _, err := (&mountAdmission{}).prepare(&config.Config{AllowCaseExposedSecrets: true}, repo, "/work", nil)
	if err != nil || !slices.Contains(mountHiddenPaths(mounts, "/work"), "pgdata") {
		t.Errorf("the box sees the folder: %v", err)
	}
	// Any change of the volume line needs an answer again.
	putHostFile(t, repo, "compose.yml", strings.Replace(body, "./pgdata:/data", "./pgdata:/elsewhere", 1), 0644)
	covered("after an edit", map[string]bool{"db /elsewhere": true, "app /app/pgdata": true})
	if again, err := ReviewServiceSecrets(repo, file); err != nil || again == nil || !slices.Equal(again.Paths(), []string{"pgdata"}) {
		t.Errorf("no new question: %+v %v", again, err)
	}
	said := captureStderr(t, func() { warnServiceFolders(repo, []string{"pgdata", "src/redis"}, nil, opened) })
	if !strings.Contains(said, "Service db uses the real folder pgdata") || strings.Contains(said, "without pgdata") || !strings.Contains(said, "Services run without src/redis.") {
		t.Errorf("notice:\n%s", said)
	}
}

// The notice says where most of the withheld files are, and what box.private
// changes. Neither changes what is withheld.
func TestWithheldPackageFilesNameTheirFolder(t *testing.T) {
	cfg, rt, spec := editorFixture(t)
	host, store := spec.Repo, t.TempDir()
	putHostFile(t, host, ".gitignore", "pgdata/\nnode_modules/\n", 0644)
	localFixtureGit(t, host, "add", ".gitignore")
	localFixtureGit(t, host, "commit", "-qm", "ignore")
	putHostFile(t, host, "pgdata/rows", "rows", 0600)
	want := []string{"node_modules/a/index.js", "node_modules/b/index.js", "notes", "web/node_modules/c.js"}
	for i, name := range want {
		putHostFile(t, host, name, name, 0644)
		if err := os.Link(filepath.Join(host, name), filepath.Join(store, fmt.Sprint(i))); err != nil {
			t.Fatal(err)
		}
	}
	lockFolder(t, host, "pgdata", 0)
	open := func() (string, []string) {
		t.Helper()
		e, err := OpenEditorCheckout(cfg, rt, spec, "")
		if err != nil {
			t.Fatal(err)
		}
		_, files := e.SkippedFiles()
		if got := e.LinkHolders(t.Context(), want); !slices.Equal(got, []LinkHolder{{"node_modules", 2}, {"web/node_modules", 1}}) {
			t.Errorf("folders %v", got)
		}
		work := e.Workspace()
		for _, name := range want {
			if _, err := os.Lstat(filepath.Join(work, name)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the box got %s: %v", name, err)
			}
		}
		g, err := e.Stop(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := g.Close(); err != nil {
			t.Fatal(err)
		}
		return work, files
	}
	if _, files := open(); !slices.Equal(files, want) {
		t.Fatalf("withheld %q", files)
	}
	said := captureStderr(t, func() { warnSkippedFiles(host, []string{"pgdata"}, want) })
	for _, part := range []string{"run without: 4", "node_modules holds 2 of them", "box.private", ".agent/project.yaml"} {
		if !strings.Contains(said, part) {
			t.Errorf("no %q in:\n%s", part, said)
		}
	}
	// The notice goes once its advice is followed.
	putHostFile(t, host, ".agent/project.yaml", "box:\n  private: [node_modules, web/node_modules]\n", 0644)
	cfg.Cache, spec.Cache = true, true
	if _, files := open(); !slices.Equal(files, []string{"notes"}) {
		t.Fatalf("still names files in a private folder: %q", files)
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

// Several readers look up the earlier baseline at once, and the first lookup
// builds its index of names.
func TestSourceBaselineCarriesLinkedFilesToTheNextOne(t *testing.T) {
	host, work, stage, _ := sourcePair(t)
	var names []string
	for i := range 20 {
		name, twin := fmt.Sprintf("src/%d", i), fmt.Sprintf("src/%d-twin", i)
		putHostFile(t, host, name, "one file", 0644)
		linkFile(t, host, name, twin)
		names = append(names, name, twin)
	}
	previous := seedSourcePair(t, host, work, stage)
	previous.authority.profile.Fold = true // the index exists only on a disk that folds letter case
	previous.folded = nil
	e, err := openSourceBaseline(t.Context(), host, work, t.TempDir(), nil, nil, false, previous, false, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer e.close()
	for _, name := range names {
		if was := previous.Unshared[name]; was.Sum == "" || e.Unshared[name] != was {
			t.Errorf("%s: carried %v, want %v", name, e.Unshared[name], was)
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

// Sharing one hidden file asks nothing of a folder co:op cannot read, except
// whether the file may have its other name in there.
func TestIgnoredShareBesideUnreadableFolder(t *testing.T) {
	repo, _ := unreadableProject(t)
	t.Setenv(ServiceStateRootEnv, t.TempDir())
	putHostFile(t, repo, ".git/info/exclude", ".settings\n.linked\n", 0644)
	putHostFile(t, repo, ".settings", "mine", 0600)
	putHostFile(t, repo, ".linked", "whose", 0600)
	if err := os.Link(filepath.Join(repo, ".linked"), filepath.Join(t.TempDir(), "other")); err != nil {
		t.Fatal(err)
	}
	share := func(name string) error {
		return ReviewIgnoredFileShare(t.Context(), repo, name, true, func() bool { return true })
	}
	if err := share(".settings"); err != nil {
		t.Fatalf("an unreadable ignored folder stopped the approval: %v", err)
	}
	if err := share(".linked"); err == nil || !strings.Contains(err.Error(), "hard link") {
		t.Errorf("shared a file that may be a hidden one: %v", err)
	}
	if err := share(".cache/x"); err == nil {
		t.Error("shared a file in a folder co:op cannot read")
	}
	if got := SharedHiddenFiles(repo); !slices.Equal(got, []string{".settings"}) {
		t.Errorf("shared %q", got)
	}
	putHostFile(t, repo, ".gitignore", "redis/\n.cache/\n", 0644)
	putHostFile(t, repo, ".git/info/exclude", ".settings\n.linked\n.more\n", 0644)
	putHostFile(t, repo, ".more", "mine", 0600)
	if err := share(".more"); !errors.Is(err, os.ErrPermission) {
		t.Errorf("a folder that can hold project files: %v", err)
	}
}

func TestGitUpdateReviewBesideUnreadableFolder(t *testing.T) {
	pinHome(t)
	spec, before := rebaseFixture(t)
	id := forkspace.Identity{Name: spec.ForkName, Generation: forkspace.Generation(spec.ForkGeneration)}
	ws := spec.Repo
	commit := func(names ...string) string {
		t.Helper()
		localFixtureGit(t, ws, append([]string{"add", "-f", "--"}, names...)...)
		localFixtureGit(t, ws, "commit", "-qm", "candidate")
		head := localFixtureGit(t, ws, "rev-parse", "HEAD")
		localFixtureGit(t, ws, "checkout", "-q", "--detach", before)
		return head
	}
	putHostFile(t, ws, "run.sh", "changed", 0755)
	program := commit("run.sh")
	putHostFile(t, ws, "app/new", "tracked", 0644)
	inside := commit("app/new")
	putHostFile(t, ws, ".git/info/exclude", "app/\n", 0644)
	putHostFile(t, ws, "app/.claude/settings.json", `{"hooks":{"PreToolUse":[{"hooks":[{"type":"command","command":"../run.sh"}]}]}}`, 0644)
	fork := func() (HostFilesReview, error) {
		return ReviewForkUpdate(t.Context(), spec.ActivityRepo, id, before, program, "first", "", "")
	}
	if review, err := fork(); err != nil || !review.Pending() {
		t.Fatalf("a program that an ignored settings file runs: %+v %v", review.Changes, err)
	}
	unlock := lockFolder(t, ws, "app", 0)
	// The fork's box can close a folder, and with it the settings above.
	if review, err := fork(); err == nil || !strings.Contains(err.Error(), filepath.Join(ws, "app")) || !strings.Contains(err.Error(), "make it readable for your user") {
		t.Fatalf("the box hid what runs the program: %+v %v", review.Changes, err)
	}
	// In the project itself the owner's rule for such folders decides.
	project := func(after, name string) error {
		_, err := reviewGitUpdate(t.Context(), ws, ws, forkspace.Identity{}, before, after, "first", "", "", map[string]bool{name: true})
		return err
	}
	if err := project(program, "run.sh"); err != nil {
		t.Errorf("an unreadable ignored folder stopped the review: %v", err)
	}
	if err := project(inside, "app/new"); err == nil || !strings.Contains(err.Error(), "cannot read the folder") {
		t.Errorf("reviewed a file in a folder co:op cannot read: %v", err)
	}
	unlock()
	putHostFile(t, ws, ".git/info/exclude", "", 0644)
	lockFolder(t, ws, "app", 0)
	if err := project(program, "run.sh"); !errors.Is(err, os.ErrPermission) {
		t.Errorf("a folder that can hold project files: %v", err)
	}
}
