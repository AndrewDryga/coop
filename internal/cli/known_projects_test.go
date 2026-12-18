package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/runtime"
)

// Only a launch refuses a project that holds Coop's own folders, so the list of projects keeps one,
// a dotfiles repository at ~/.config say. The home folder is never listed.
func TestRememberProjectKeepsAProjectThatHoldsCoopsFolders(t *testing.T) {
	dotfiles, home := initRepo(t), initRepo(t)
	t.Setenv("XDG_CONFIG_HOME", dotfiles)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("HOME", home)
	box.RememberProject(dotfiles)
	box.RememberProject(home)
	want, err := filepath.EvalSymlinks(dotfiles)
	if err != nil {
		t.Fatal(err)
	}
	if known := box.KnownProjects(); len(known) != 1 || known[0].Path != want {
		t.Errorf("known projects = %+v; want only %s, which holds Coop's settings folder", known, want)
	}
}

// A command records the project it runs in once, never a fork's folder, and the listing leaves
// out a project whose folder is gone.
func TestRememberProjectListsWhatIsStillThere(t *testing.T) {
	first, second := initRepo(t), initRepo(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	box.RememberProject(first)
	box.RememberProject(second)
	known := box.KnownProjects()
	if len(known) != 2 {
		t.Fatalf("known projects = %+v, want the two recorded", known)
	}
	dir, err := box.KnownProjectsDir()
	if err != nil {
		t.Fatal(err)
	}
	file := box.KnownProjectFile(dir, known[0].Path)
	before, err := os.Stat(file)
	if err != nil {
		t.Fatalf("the record is not under the name its path gives: %v", err)
	}
	if mode := before.Mode().Perm(); mode != 0o600 {
		t.Errorf("record mode = %o, want 600", mode)
	}
	time.Sleep(20 * time.Millisecond)
	box.RememberProject(known[0].Path) // still fresh
	if after, err := os.Stat(file); err != nil || !after.ModTime().Equal(before.ModTime()) {
		t.Errorf("a fresh record was written again (%v)", err)
	}

	// A fork's folder is a Git repository too, and is not a project.
	fork := filepath.Join(filepath.Dir(first), filepath.Base(first)+forkspace.Suffix, "one")
	if err := os.MkdirAll(fork, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, fork, "init", "-q")
	box.RememberProject(fork)
	if got := box.KnownProjects(); len(got) != 2 {
		t.Errorf("a fork's folder was recorded: %+v", got)
	}

	// A record copied under another name is not believed.
	body, _ := os.ReadFile(file)
	if err := os.WriteFile(filepath.Join(dir, strings.Repeat("0", 64)+".json"), body, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := box.KnownProjects(); len(got) != 2 {
		t.Errorf("a record under the wrong name was listed: %+v", got)
	}

	// A folder that is gone is left out; its record goes only once it is old.
	gone := known[1].Path
	if err := os.RemoveAll(gone); err != nil {
		t.Fatal(err)
	}
	if got := box.KnownProjects(); len(got) != 1 || got[0].Path != known[0].Path {
		t.Fatalf("after removing a project, known = %+v", got)
	}
	goneFile := box.KnownProjectFile(dir, gone)
	if _, err := os.Stat(goneFile); err != nil {
		t.Fatalf("a fresh record of a missing folder was removed: %v", err)
	}
	old, _ := json.Marshal(box.KnownProject{Path: gone, UsedAt: time.Now().Add(-2 * box.KnownProjectKept)})
	if err := os.WriteFile(goneFile, old, 0o600); err != nil {
		t.Fatal(err)
	}
	box.KnownProjects()
	if _, err := os.Stat(goneFile); !os.IsNotExist(err) {
		t.Errorf("an old record of a missing folder was kept (%v)", err)
	}
}

// --all-projects prints every recorded project as its own status document.
func TestStatusAllProjects(t *testing.T) {
	first, second := initRepo(t), initRepo(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	box.RememberProject(first)
	box.RememberProject(second)
	a := &app{cfg: freshConfig(t), rt: runtime.Runtime{Name: fakeRuntimeScript(t, "", "")}, rtSet: true}
	var code int
	var err error
	out := captureStdout(t, func() { code, err = a.cmdStatus([]string{"--json", "--all-projects"}) })
	var got struct {
		Version  int
		Projects []struct {
			Version int
			Project string
			Branch  struct{ Name string }
		}
	}
	if code != 0 || err != nil || json.Unmarshal([]byte(out), &got) != nil {
		t.Fatalf("status --all-projects = (%d, %v):\n%s", code, err, out)
	}
	if got.Version != 1 || len(got.Projects) != 2 || got.Projects[0].Project == got.Projects[1].Project {
		t.Fatalf("projects = %+v, want the two recorded", got.Projects)
	}
	for _, p := range got.Projects {
		if p.Version != 2 || p.Branch.Name != "main" {
			t.Errorf("a project is not its own status document: %+v", p)
		}
	}
}

// One --watch follows every project: a change prints that project's line only, a project Coop is
// first run in joins, and one whose folder is gone leaves without a line. Each step waits for the
// line before it, so a slow machine changes only how long the test takes.
func TestStatusWatchFollowsEveryProject(t *testing.T) {
	first, second, third := initRepo(t), initRepo(t), initRepo(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	box.RememberProject(first)
	box.RememberProject(second)
	names := map[string]string{resolved(t, first): "first", resolved(t, second): "second", resolved(t, third): "third"}
	a := &app{cfg: freshConfig(t), rt: runtime.Runtime{Name: fakeRuntimeScript(t, "", "")}, rtSet: true}
	// The first folder goes away just after a listing that still holds it, so the watch compares
	// its stamps, finds them moved and reads a folder that is gone. That read must print nothing.
	var leave atomic.Bool
	projects := func() []string {
		list := box.KnownProjectPaths()
		if leave.CompareAndSwap(true, false) {
			// Moved away in one step, so the watch never reads half a project.
			_ = os.Rename(first, first+"-gone")
			box.RememberProject(third)
		}
		return list
	}

	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = writer
	defer func() { os.Stdout = stdout; _ = writer.Close() }()
	lines := make(chan string, 16)
	go func() {
		defer close(lines)
		scan := bufio.NewScanner(reader)
		scan.Buffer(nil, 1<<20)
		for scan.Scan() {
			var doc struct{ Project string }
			if err := json.Unmarshal(scan.Bytes(), &doc); err != nil {
				lines <- "not a status document: " + scan.Text()
				continue
			}
			lines <- names[doc.Project]
		}
	}()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	watched := make(chan error, 1)
	go func() {
		code, err := a.watchStatus(ctx, projects, 50*time.Millisecond)
		if err == nil && code != 0 {
			err = fmt.Errorf("exit code %d", code)
		}
		watched <- err
	}()

	var seen []string
	next := func(want ...string) {
		t.Helper()
		select {
		case line := <-lines:
			seen = append(seen, line)
			if !slices.Contains(want, line) {
				t.Fatalf("watch printed lines for %v, want first and second, then second, then third", seen)
			}
		case err := <-watched:
			t.Fatalf("watch ended after lines for %v: %v", seen, err)
		case <-time.After(time.Minute):
			t.Fatalf("watch printed lines for %v, then nothing for a minute", seen)
		}
	}
	// The first two start in either order; then the change, then the new project.
	next("first", "second")
	next(map[string]string{"first": "second", "second": "first"}[seen[0]])
	_ = os.MkdirAll(filepath.Join(second, ".agent"), 0o755)
	_ = os.WriteFile(filepath.Join(second, ".agent", "project.yaml"), []byte("gate: make check\n"), 0o644)
	next("second")
	leave.Store(true)
	next("third")

	cancel()
	if err := <-watched; err != nil {
		t.Errorf("watch = %v", err)
	}
	os.Stdout = stdout
	_ = writer.Close()
	for line := range lines {
		seen = append(seen, line)
		t.Errorf("watch printed lines for %v, want nothing after third", seen)
	}
}

// resolved is a test folder's path as the record keeps it; a removed folder keeps the spelling of
// its parent.
func resolved(t *testing.T, path string) string {
	t.Helper()
	parent, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(parent, filepath.Base(path))
}

func TestDesktopProjectDiscovery(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	a := &app{cfg: freshConfig(t), rt: runtime.Runtime{Name: fakeRuntimeScript(t, "", "")}, rtSet: true}
	var code int
	var err error
	for _, count := range []int{0, 1} {
		if count == 1 {
			a.cfg.RepoOverride = initRepo(t)
			captureStdout(t, func() { code, err = a.dispatch([]string{"__desktop-status", "--json"}) })
			if code != 0 || err != nil {
				t.Fatalf("adding a project: %d, %v", code, err)
			}
		}
		out := captureStdout(t, func() { code, err = a.dispatch([]string{"__desktop-status", "--projects"}) })
		var paths []string
		if code != 0 || err != nil || json.Unmarshal([]byte(out), &paths) != nil || paths == nil || len(paths) != count {
			t.Fatalf("desktop project paths (%d) = %q, %d, %v", count, out, code, err)
		}
		if count == 0 {
			continue
		}
		out = captureStdout(t, func() { code, err = a.dispatch([]string{"__desktop-status", "--json", "--all-projects"}) })
		if strings.Count(out, "\n") != 1 {
			t.Fatal("desktop status must be one compact JSON line")
		}
		var got statusAllJSON
		if code != 0 || err != nil || json.Unmarshal([]byte(out), &got) != nil || len(got.Projects) != 1 {
			t.Fatalf("desktop status = %q, %d, %v", out, code, err)
		}
		p := got.Projects[0]
		if p.Project != paths[0] || p.Branch == nil || p.Branch.Name != "main" || len(p.Accounts.Agents) != 0 {
			t.Fatalf("wrong desktop projection for %q", paths[0])
		}
	}
}
