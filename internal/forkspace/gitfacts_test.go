package forkspace

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// factsRepo makes a repository with two commits on main, a tag, a second branch and a
// remote-tracking ref, all in a temporary folder.
func factsRepo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "global"))
	for _, key := range []string{"GIT_AUTHOR_NAME", "GIT_COMMITTER_NAME"} {
		t.Setenv(key, "Test")
	}
	for _, key := range []string{"GIT_AUTHOR_EMAIL", "GIT_COMMITTER_EMAIL"} {
		t.Setenv(key, "test@example.com")
	}
	repo := filepath.Join(t.TempDir(), "project")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "init", "-q", "-b", "main")
	factsCommit(t, repo, "one")
	factsCommit(t, repo, "two")
	gitIn(t, repo, "tag", "v1")
	gitIn(t, repo, "branch", "topic")
	gitIn(t, repo, "update-ref", "refs/remotes/origin/main", "HEAD")
	return repo
}

func factsCommit(t *testing.T, repo, name string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(repo, name), []byte(name), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "add", name)
	gitIn(t, repo, "commit", "-q", "-m", name)
}

func factsID(t *testing.T, repo, rev string) string {
	t.Helper()
	out, err := exec.Command("git", "-C", repo, "rev-parse", rev).Output()
	if err != nil {
		t.Fatalf("rev-parse %s: %v", rev, err)
	}
	return strings.TrimSpace(string(out))
}

func factsCapture(t *testing.T, repo string) *GitFacts {
	t.Helper()
	facts, err := CaptureGitFacts(repo)
	if err != nil || facts == nil {
		t.Fatalf("CaptureGitFacts = %v, %v", facts, err)
	}
	return facts
}

func factsRows(facts *GitFacts) []string {
	var rows []string
	for _, change := range facts.Changes() {
		row := change.Row(func(s string) string { return s })
		if change.Fix != "" {
			row += " => " + change.Fix // the command, which a report prints on the next line
		}
		rows = append(rows, row)
	}
	return rows
}

func TestGitFactsListEachLostRefOnce(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, repo string)
		old    string // the revision, before the change, that the row names
		want   string // the row, with %[1]s for the old id, %[2]s its short form, %[3]s HEAD~1 and %[4]s the new HEAD
	}{
		{"a moved tag", func(t *testing.T, repo string) { gitIn(t, repo, "tag", "-f", "v1", "HEAD~1") }, "v1",
			"refs/tags/v1 · moved from %[2]s to %[3]s, old commit exists => git update-ref refs/tags/v1 %[1]s"},
		{"a deleted branch", func(t *testing.T, repo string) { gitIn(t, repo, "branch", "-D", "topic") }, "topic",
			"refs/heads/topic · gone, was %[2]s, old commit exists => git update-ref refs/heads/topic %[1]s"},
		{"a dropped stash", func(t *testing.T, repo string) { gitIn(t, repo, "stash", "drop") }, "refs/stash",
			"stash@{0} · dropped, was %[2]s, old commit exists => git stash store %[1]s"},
		{"a remote-tracking ref set back", func(t *testing.T, repo string) {
			gitIn(t, repo, "update-ref", "refs/remotes/origin/main", "HEAD~1")
		}, "origin/main",
			"1 remote-tracking ref · gone or rewritten"},
		{"a pruned remote-tracking ref", func(t *testing.T, repo string) {
			gitIn(t, repo, "update-ref", "-d", "refs/remotes/origin/main")
		}, "origin/main", "1 remote-tracking ref · gone or rewritten"},
		{"another branch set back", func(t *testing.T, repo string) {
			gitIn(t, repo, "update-ref", "refs/heads/topic", "HEAD~1")
		}, "topic", "refs/heads/topic · rewritten from %[2]s to %[3]s, old commit exists => git update-ref refs/heads/topic %[1]s"},
		{"an amend past the start tip", func(t *testing.T, repo string) {
			gitIn(t, repo, "commit", "-q", "--amend", "-m", "other")
		}, "main", "refs/heads/main · rewritten from %[2]s to %[4]s, old commit exists => git update-ref refs/heads/main %[1]s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := factsRepo(t)
			if err := os.WriteFile(filepath.Join(repo, "one"), []byte("edited"), 0o644); err != nil {
				t.Fatal(err)
			}
			gitIn(t, repo, "stash")
			old, parent := factsID(t, repo, tc.old), factsID(t, repo, "HEAD~1")
			facts := factsCapture(t, repo)
			tc.change(t, repo)
			want := tc.want
			if strings.Contains(want, "%") {
				want = fmt.Sprintf(want, old, old[:7], parent[:7], factsID(t, repo, "HEAD")[:7])
			}
			if rows := factsRows(facts); len(rows) != 1 || rows[0] != want {
				t.Errorf("rows = %q, want only %q", rows, want)
			}
		})
	}
}

// Ordinary work in a box moves refs too, and none of it loses anything.
func TestGitFactsLeaveOrdinaryWorkOut(t *testing.T) {
	for name, change := range map[string]func(t *testing.T, repo string){
		"nothing":      func(*testing.T, string) {},
		"a commit":     func(t *testing.T, repo string) { factsCommit(t, repo, "three") },
		"a new branch": func(t *testing.T, repo string) { gitIn(t, repo, "branch", "fresh") },
		"a new tag":    func(t *testing.T, repo string) { gitIn(t, repo, "tag", "v2") },
		"a new stash": func(t *testing.T, repo string) {
			if err := os.WriteFile(filepath.Join(repo, "two"), []byte("edited"), 0o644); err != nil {
				t.Fatal(err)
			}
			gitIn(t, repo, "stash")
		},
		"a fetch that moves a remote-tracking ref forward": func(t *testing.T, repo string) {
			factsCommit(t, repo, "three")
			gitIn(t, repo, "update-ref", "refs/remotes/origin/main", "HEAD")
		},
		"a commit on another branch": func(t *testing.T, repo string) {
			gitIn(t, repo, "checkout", "-q", "topic")
			factsCommit(t, repo, "three")
		},
		"a commit after switching branch": func(t *testing.T, repo string) {
			factsCommit(t, repo, "three")
			gitIn(t, repo, "checkout", "-q", "topic")
		},
	} {
		t.Run(name, func(t *testing.T) {
			repo := factsRepo(t)
			gitIn(t, repo, "update-ref", "refs/remotes/origin/main", "HEAD~1")
			gitIn(t, repo, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
			if err := os.WriteFile(filepath.Join(repo, "one"), []byte("edited"), 0o644); err != nil {
				t.Fatal(err)
			}
			gitIn(t, repo, "stash")
			facts := factsCapture(t, repo)
			change(t, repo)
			if rows := factsRows(facts); len(rows) != 0 {
				t.Errorf("rows = %q, want none", rows)
			}
		})
	}
}

// A fetch is counted beside a real change, and a name a shell would read is quoted in the command.
func TestGitFactsCountForwardedRemotesAndQuoteNames(t *testing.T) {
	repo := factsRepo(t)
	gitIn(t, repo, "update-ref", "refs/remotes/origin/main", "HEAD~1")
	gitIn(t, repo, "update-ref", "refs/remotes/origin/next", "HEAD~1")
	gitIn(t, repo, "update-ref", "refs/tags/$(id)", "HEAD")
	gitIn(t, repo, "checkout", "-q", "--detach")
	old := factsID(t, repo, "HEAD")
	facts := factsCapture(t, repo)
	gitIn(t, repo, "update-ref", "refs/remotes/origin/main", "HEAD")
	gitIn(t, repo, "update-ref", "refs/remotes/origin/next", "HEAD")
	gitIn(t, repo, "update-ref", "-d", "refs/tags/$(id)")
	gitIn(t, repo, "checkout", "-q", "HEAD~1")
	want := []string{
		"refs/tags/$(id) · gone, was " + old[:7] + ", old commit exists => git update-ref 'refs/tags/$(id)' " + old,
		"HEAD · detached at " + old[:7] + ", now elsewhere, old commit exists => git checkout --detach " + old,
		"2 remote-tracking refs · moved forward",
	}
	if rows := factsRows(facts); strings.Join(rows, "\n") != strings.Join(want, "\n") {
		t.Errorf("rows =\n%s\nwant\n%s", strings.Join(rows, "\n"), strings.Join(want, "\n"))
	}
}

func TestGitFactsBoundManyChangedRefs(t *testing.T) {
	repo := factsRepo(t)
	var create, remove strings.Builder
	head := factsID(t, repo, "HEAD")
	for i := range 300 {
		fmt.Fprintf(&create, "create refs/tags/many-%03d %s\n", i, head)
		fmt.Fprintf(&remove, "delete refs/tags/many-%03d\n", i)
	}
	batch := func(input string) {
		cmd := exec.Command("git", "-C", repo, "update-ref", "--stdin")
		cmd.Stdin = strings.NewReader(input)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("update-ref: %v\n%s", err, out)
		}
	}
	batch(create.String())
	facts := factsCapture(t, repo)
	batch(remove.String())
	rows := factsRows(facts)
	if len(rows) != gitChangeRows+1 || rows[gitChangeRows] != "280 more refs · changed" {
		t.Errorf("%d rows, last %q, want %d and a count of the rest", len(rows), rows[len(rows)-1], gitChangeRows+1)
	}
}

func TestGitFactsSubmodulePointers(t *testing.T) {
	repo := factsRepo(t)
	head := factsID(t, repo, "HEAD")
	gitIn(t, repo, "update-index", "--add", "--cacheinfo", "160000,"+head+",libs/one")
	gitIn(t, repo, "update-index", "--add", "--cacheinfo", "160000,"+head+",libs/two")
	write := func(path, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	module := func(name string) {
		t.Helper()
		for _, folder := range []string{"objects", "refs"} {
			if err := os.MkdirAll(filepath.Join(repo, ".git", "modules", name, folder), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
	write(filepath.Join(repo, ".gitmodules"), "")
	write(filepath.Join(repo, "libs", "one", ".git"), "gitdir: ../../.git/modules/libs/one\n")
	write(filepath.Join(repo, "libs", "two", ".git"), "gitdir: ../../.git/modules/libs/two\n")
	module("libs/one")
	module("libs/two")
	facts := factsCapture(t, repo)
	if rows := factsRows(facts); len(rows) != 0 {
		t.Fatalf("rows = %q, want none before a change", rows)
	}

	write(filepath.Join(repo, "libs", "one", ".git"), "gitdir: ../../elsewhere\n")
	if rows := factsRows(facts); len(rows) != 1 || rows[0] != "libs/one/.git · changed · was: gitdir: ../../.git/modules/libs/one" {
		t.Errorf("after a new target: rows = %q", rows)
	}
	pointer := filepath.Join(repo, "libs", "one", ".git")
	if err := os.Remove(pointer); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(pointer, 0o755); err != nil {
		t.Fatal(err)
	}
	module("planted")
	want := []string{"libs/one/.git · was a file, now a folder", ".git/modules/planted · new Git folder"}
	if rows := factsRows(facts); strings.Join(rows, "\n") != strings.Join(want, "\n") {
		t.Errorf("after a swap: rows = %q, want %q", rows, want)
	}
}

func TestGitFactsOperationMarkers(t *testing.T) {
	for _, tc := range []struct{ file, marker, want string }{
		{"sequencer/todo", "", "Git sequence"},
		{"sequencer/opts", "CHERRY_PICK_HEAD", "cherry-pick"},
		{"sequencer/head", "REVERT_HEAD", "revert"},
		{"BISECT_START", "", "bisect"},
		{"rebase-merge/stopped-sha", "", "rebase"},
		{"rebase-apply/original-commit", "", "rebase"},
		{"rebase-merge/update-refs", "", "rebase"},
		{"rebase-merge/author-script", "", "rebase"},
		{"rebase-apply/abort-safety", "", "rebase"},
		{"MERGE_MSG", "MERGE_HEAD", "merge"},
		{"MERGE_MSG", "rebase-merge/head-name", "rebase"},
		{"REBASE_HEAD", "rebase-apply/next", "rebase"},
		{"MERGE_AUTOSTASH", "MERGE_HEAD", "merge"},
		{"MERGE_MODE", "MERGE_HEAD", "merge"},
		{"MERGE_MSG", "CHERRY_PICK_HEAD", "cherry-pick"},
	} {
		t.Run(tc.file, func(t *testing.T) {
			repo := factsRepo(t)
			before := factsCapture(t, repo)
			write := func(name, data string) {
				t.Helper()
				file := filepath.Join(repo, ".git", name)
				if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(file, []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.marker != "" {
				write(tc.marker, factsID(t, repo, "HEAD")+"\n")
			}
			write(tc.file, "private first value")
			want := tc.want + " · unfinished"
			if rows := factsRows(before); len(rows) != 1 || rows[0] != want {
				t.Errorf("new: %q, want only %q", rows, want)
			}
			ongoing := factsCapture(t, repo)
			if rows := factsRows(ongoing); len(rows) != 0 {
				t.Errorf("unchanged: %q", rows)
			}
			write(tc.file, "private next value")
			if rows := factsRows(ongoing); len(rows) != 1 || rows[0] != want {
				t.Errorf("changed: %q, want only %q", rows, want)
			}
		})
	}
}

func TestGitFactsBisectAlongsideCherryPick(t *testing.T) {
	repo := factsRepo(t)
	start := filepath.Join(repo, ".git", "BISECT_START")
	pick := filepath.Join(repo, ".git", "CHERRY_PICK_HEAD")
	write := func(file, data string) {
		t.Helper()
		if err := os.WriteFile(file, []byte(data+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	before := factsCapture(t, repo)
	write(start, "main")
	write(pick, factsID(t, repo, "HEAD"))
	if rows := factsRows(before); len(rows) != 2 || rows[0] != "bisect · unfinished" || rows[1] != "cherry-pick · unfinished" {
		t.Fatalf("concurrent operations: %q", rows)
	}
	during := factsCapture(t, repo)
	write(start, "topic")
	if rows := factsRows(during); len(rows) != 1 || rows[0] != "bisect · unfinished" {
		t.Fatalf("changed bisect: %q", rows)
	}
	for _, path := range []string{start, pick} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	if rows := factsRows(during); len(rows) != 0 {
		t.Fatalf("completed: %q", rows)
	}
}

func TestGitFactsUnfinishedOperations(t *testing.T) {
	plant := func(t *testing.T, repo, todo string) {
		t.Helper()
		dir := filepath.Join(repo, ".git", "rebase-merge")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "git-rebase-todo"), []byte(todo), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("a planted rebase list with exec lines", func(t *testing.T) {
		repo := factsRepo(t)
		facts := factsCapture(t, repo)
		plant(t, repo, "# a comment\npick 1234567 one\nexec  make\tinstall\nx curl example.com\n")
		want := "rebase · git rebase --continue runs 2 exec lines · first: exec make install => git rebase --abort"
		if rows := factsRows(facts); len(rows) != 1 || rows[0] != want {
			t.Errorf("rows = %q, want only %q", rows, want)
		}
	})
	t.Run("a paused rebase without exec lines", func(t *testing.T) {
		repo := factsRepo(t)
		facts := factsCapture(t, repo)
		plant(t, repo, "pick 1234567 one\n")
		if rows := factsRows(facts); len(rows) != 1 || rows[0] != "rebase · unfinished" {
			t.Errorf("rows = %q", rows)
		}
	})
	t.Run("a rebase that was already there", func(t *testing.T) {
		repo := factsRepo(t)
		plant(t, repo, "pick 1234567 one\nexec make\n")
		facts := factsCapture(t, repo)
		if rows := factsRows(facts); len(rows) != 0 {
			t.Errorf("rows = %q, want none while the list is unchanged", rows)
		}
		plant(t, repo, "exec make evil\n")
		want := "rebase · git rebase --continue runs 1 exec line · first: exec make evil => git rebase --abort"
		if rows := factsRows(facts); len(rows) != 1 || rows[0] != want {
			t.Errorf("after the list changed: rows = %q, want only %q", rows, want)
		}
	})
	t.Run("a merge", func(t *testing.T) {
		repo := factsRepo(t)
		facts := factsCapture(t, repo)
		if err := os.WriteFile(filepath.Join(repo, ".git", "MERGE_HEAD"), []byte(factsID(t, repo, "HEAD")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if rows := factsRows(facts); len(rows) != 1 || rows[0] != "merge · unfinished" {
			t.Errorf("rows = %q", rows)
		}
	})
}

// A folder that is not a repository, and a checkout whose .git is a pointer, have no report.
func TestGitFactsSkipWhatABoxCannotReach(t *testing.T) {
	plain := t.TempDir()
	if facts, err := CaptureGitFacts(plain); facts != nil || err != nil {
		t.Errorf("no repository: CaptureGitFacts = %v, %v", facts, err)
	}
	if err := os.WriteFile(filepath.Join(plain, ".git"), []byte("gitdir: /elsewhere\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if facts, err := CaptureGitFacts(plain); facts != nil || err != nil {
		t.Errorf("a pointer file: CaptureGitFacts = %v, %v", facts, err)
	}
	var none *GitFacts
	if rows := none.Changes(); rows != nil {
		t.Errorf("nil facts: rows = %q", rows)
	}
}

// A symbolic ref is restored with symbolic-ref, and only when it named a ref: Git takes a link to
// any name, and that name is the box's text.
func TestGitFactsSymbolicRefs(t *testing.T) {
	repo := factsRepo(t)
	gitIn(t, repo, "symbolic-ref", "refs/heads/alias", "refs/heads/topic")
	gitIn(t, repo, "symbolic-ref", "refs/heads/odd", "refs/heads/topic")
	if err := os.WriteFile(filepath.Join(repo, ".git", "refs", "heads", "odd"), []byte("ref: refs/heads/topic\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := factsID(t, repo, "topic")
	facts := factsCapture(t, repo)
	facts.refs["refs/heads/odd"] = gitFactRef{id: old, symref: "-x"}
	gitIn(t, repo, "symbolic-ref", "refs/heads/alias", "refs/heads/main")
	gitIn(t, repo, "symbolic-ref", "refs/heads/v", "refs/heads/main")
	gitIn(t, repo, "update-ref", "--no-deref", "refs/tags/v1", old)
	gitIn(t, repo, "symbolic-ref", "refs/tags/v1", "refs/heads/main")
	want := []string{
		"refs/heads/alias · link changed · was: refs/heads/topic => git symbolic-ref -- refs/heads/alias refs/heads/topic",
		"refs/heads/odd · link changed · was: -x",
		"refs/tags/v1 · now a link, was " + old[:7] + ", old commit exists · now: refs/heads/main => git update-ref --no-deref refs/tags/v1 " + old,
	}
	if rows := factsRows(facts); strings.Join(rows, "\n") != strings.Join(want, "\n") {
		t.Errorf("rows =\n%s\nwant\n%s", strings.Join(rows, "\n"), strings.Join(want, "\n"))
	}
}

// Text a box wrote stays inside its own field: the field separator and a space that is not the
// plain one are written as codes, and the command is not part of the row.
func TestGitChangeRowKeepsBoxTextInItsField(t *testing.T) {
	change := GitChange{Name: "refs/tags/a\u00a0·\u00a0git", What: "gone", Detail: "first: exec x · git push\u2003--force", Fix: "git update-ref a b"}
	want := `refs/tags/a\u00A0\u00B7\u00A0git · gone · first: exec x \u00B7 git push\u2003--force`
	if got := change.Row(func(s string) string { return s }); got != want {
		t.Errorf("Row = %q, want %q", got, want)
	}
}

// Git versions differ on whether to ignore special refs or wait for a writer.
// Refuse these stores before starting Git so the comparison never reports partial facts.
func TestGitFactsDoNotWaitOnAFIFO(t *testing.T) {
	limit := gitFactsLimit
	gitFactsLimit = time.Second
	t.Cleanup(func() { gitFactsLimit = limit })
	within := func(t *testing.T, what string, fn func()) {
		t.Helper()
		start := time.Now()
		fn()
		if took := time.Since(start); took > 2*gitFactsLimit+10*time.Second {
			t.Errorf("%s took %s", what, took)
		}
	}
	for name, plant := range map[string]func(t *testing.T, repo string) string{
		"a ref": func(t *testing.T, repo string) string { return filepath.Join(repo, ".git", "refs", "heads", "pipe") },
		"the stash's log": func(t *testing.T, repo string) string {
			log := filepath.Join(repo, ".git", "logs", "refs", "stash")
			if err := os.Remove(log); err != nil {
				t.Fatal(err)
			}
			return log
		},
	} {
		t.Run(name, func(t *testing.T) {
			repo := factsRepo(t)
			if err := os.WriteFile(filepath.Join(repo, "one"), []byte("edited"), 0o644); err != nil {
				t.Fatal(err)
			}
			gitIn(t, repo, "stash")
			facts := factsCapture(t, repo)
			if err := syscall.Mkfifo(plant(t, repo), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(filepath.Join(repo, ".git", "refs", "heads", "topic")); err != nil {
				t.Fatal(err) // a change the comparison would list, were it not stopped
			}
			within(t, "the comparison", func() {
				if rows := factsRows(facts); len(rows) != 0 {
					t.Errorf("rows = %q, want none from a comparison that was stopped", rows)
				}
			})
			within(t, "the capture", func() {
				if again, err := CaptureGitFacts(repo); again != nil || err == nil || !strings.Contains(err.Error(), "special file") {
					t.Errorf("CaptureGitFacts = %v, %v, want no facts and an error", again, err)
				}
			})
		})
	}
}

// A stash whose log Git cannot read says nothing about dropped entries.
func TestGitFactsSkipAStashGitCannotRead(t *testing.T) {
	repo := factsRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "one"), []byte("edited"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "stash")
	facts := factsCapture(t, repo)
	log := filepath.Join(repo, ".git", "logs", "refs", "stash")
	if err := os.Remove(log); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(log, 0o755); err != nil {
		t.Fatal(err)
	}
	if rows := factsRows(facts); len(rows) != 0 {
		t.Errorf("rows = %q, want none", rows)
	}
}

// A folder with as many names as one read takes may hold more, so no new folder is reported.
func TestGitModuleFactsStopAtAFullFolder(t *testing.T) {
	repo := factsRepo(t)
	modules := filepath.Join(repo, ".git", "modules")
	if err := os.Mkdir(modules, 0o755); err != nil {
		t.Fatal(err)
	}
	// Files, so that only the size of this one folder can stop the walk.
	for i := range gitModuleFolders {
		if err := os.WriteFile(filepath.Join(modules, fmt.Sprintf("m%04d", i)), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git, err := os.OpenRoot(filepath.Join(repo, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	defer git.Close()
	if found := gitModuleFacts(git); found != nil {
		t.Errorf("gitModuleFacts = %d folders, want nil for a list that may be cut short", len(found))
	}
}

func TestGitFactsReplacementRefsAndReview(t *testing.T) {
	repo := factsRepo(t)
	read := func() string {
		t.Helper()
		digest, err := ObserveReviewBase(t.Context(), repo, []string{"one"}, nil, false)
		if err != nil {
			t.Fatal(err)
		}
		return digest
	}
	a := factsID(t, repo, "HEAD:one")
	b := factsID(t, repo, "HEAD:two")
	name := "refs/replace/" + a
	original := read()
	f := factsCapture(t, repo)
	gitIn(t, repo, "branch", "other")
	gitIn(t, repo, "tag", "v2")
	if original != read() || len(f.Changes()) != 0 {
		t.Fatal("new tags or branches invalidated review")
	}
	gitIn(t, repo, "replace", a, b)
	added := read()
	if added == original {
		t.Error("new replacement left the approval valid")
	}
	if rows := f.Changes(); len(rows) != 1 || rows[0].Name != name || rows[0].Fix != "" || !strings.Contains(rows[0].What, shortID(b)) {
		t.Errorf("new replacement: %+v", rows)
	}
	f = factsCapture(t, repo)
	gitIn(t, repo, "pack-refs", "--all")
	if got := read(); got != added || len(f.Changes()) != 0 {
		t.Error("packing changed the review")
	}
	factsCommit(t, repo, "third")
	if read() != added {
		t.Error("unrelated commit invalidated review")
	}
	out, err := ObserveGit(t.Context(), repo, "cat-file", "blob", a)
	if err != nil || string(out) != "one" {
		t.Fatalf("trusted view: %q %v", out, err)
	}
	c := factsID(t, repo, "HEAD:third")
	gitIn(t, repo, "replace", "-f", a, c)
	if read() == added || len(f.Changes()) != 1 {
		t.Error("missed a retargeted replacement")
	}
	f = factsCapture(t, repo)
	gitIn(t, repo, "replace", "-d", a)
	if read() != original || len(f.Changes()) != 1 {
		t.Error("missed a removed replacement")
	}
	// A symbolic ref can point to the same object through a different ref.
	gitIn(t, repo, "symbolic-ref", name, "refs/heads/topic")
	symbolic := read()
	gitIn(t, repo, "symbolic-ref", name, "refs/heads/other")
	if symbolic == read() {
		t.Error("missed a changed symbolic destination")
	}
	f = factsCapture(t, repo)
	prior := read()
	gitIn(t, repo, "update-ref", "refs/heads/other", "HEAD")
	if rows := f.Changes(); prior == read() || len(rows) != 1 || rows[0].Name != name || rows[0].Fix != "" {
		t.Errorf("symbolic replacement changed target: %+v", rows)
	}
}
