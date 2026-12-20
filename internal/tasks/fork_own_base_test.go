package tasks

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/AndrewDryga/coop/internal/forkspace"
)

// ownBaseRepo is a repository whose main branch made two commits, was forked as "fork", and then
// had those two commits rewritten onto a new one. build makes the fork's history on top of the two
// old commits, whose IDs it is given.
func ownBaseRepo(t *testing.T, build func(ws string, old []string)) (ws, parent, head string) {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	ws = t.TempDir()
	git(t, ws, "init", "-q", "-b", "main")
	writeTaskFile(t, filepath.Join(ws, "base.txt"), "base\n")
	git(t, ws, "add", "base.txt")
	git(t, ws, "commit", "-qm", "base")
	base := forkspace.GitOut(ws, "rev-parse", "HEAD")
	var old []string
	for _, file := range []string{"one", "two"} {
		writeTaskFile(t, filepath.Join(ws, file+".txt"), file+"\n")
		git(t, ws, "add", file+".txt")
		git(t, ws, "commit", "-qm", "add "+file)
		old = append(old, forkspace.GitOut(ws, "rev-parse", "HEAD"))
	}
	git(t, ws, "checkout", "-q", "-b", "fork")
	build(ws, old)
	head = forkspace.GitOut(ws, "rev-parse", "HEAD")
	git(t, ws, "checkout", "-q", "main")
	git(t, ws, "reset", "-q", "--hard", base)
	writeTaskFile(t, filepath.Join(ws, "remote.txt"), "remote\n")
	git(t, ws, "add", "remote.txt")
	git(t, ws, "commit", "-qm", "a commit from the remote")
	git(t, ws, "cherry-pick", old[0], old[1])
	return ws, forkspace.GitOut(ws, "rev-parse", "HEAD"), head
}

func TestForkOwnBaseSetsAsideOnlyLeadingCopiesOfTheParentsCommits(t *testing.T) {
	work := func(t *testing.T, ws, message string) {
		t.Helper()
		writeTaskFile(t, filepath.Join(ws, "fork.txt"), message+"\n")
		git(t, ws, "add", "fork.txt")
		git(t, ws, "commit", "-qm", message)
	}
	cases := []struct {
		name   string
		build  func(t *testing.T, ws string, old []string)
		own    []string
		copies int
		base   string // a revision in terms of the fork's head; "" is where the fork parts from main
		// A history that is not one line of the fork's commits may be refused instead.
		orRefused bool
	}{
		{name: "both rewritten commits lead", copies: 2, base: "fork~1",
			build: func(t *testing.T, ws string, _ []string) { work(t, ws, "work") }},
		{name: "a commit that binds one of the fork's own tasks is no copy", own: []string{"mine"},
			build: func(t *testing.T, ws string, old []string) {
				git(t, ws, "reset", "-q", "--hard", old[0]+"~1")
				git(t, ws, "cherry-pick", "-n", old[0])
				git(t, ws, "commit", "-qm", "add one\n\nCoop-Task: mine")
			}},
		{name: "a copy above the fork's own commit is the fork's", copies: 1, base: "fork~2",
			build: func(t *testing.T, ws string, old []string) {
				git(t, ws, "reset", "-q", "--hard", old[0])
				work(t, ws, "work")
				git(t, ws, "cherry-pick", old[1])
			}},
		{name: "a commit with the same author and message and no change is no copy",
			build: func(t *testing.T, ws string, old []string) {
				git(t, ws, "reset", "-q", "--hard", old[0]+"~1")
				git(t, ws, "commit", "-q", "--allow-empty", "-C", old[0])
			}},
		{name: "one commit of the parent stands for one copy", copies: 2, base: "fork~1",
			build: func(t *testing.T, ws string, old []string) {
				// A second commit with the second one's author, message and line edits, in another place.
				writeTaskFile(t, filepath.Join(ws, "two.txt"), "two\ntwo\n")
				git(t, ws, "commit", "-qa", "-C", old[1])
			}},
		{name: "a merge ends the copies", copies: 1, base: "fork~1", orRefused: true,
			build: func(t *testing.T, ws string, old []string) {
				git(t, ws, "reset", "-q", "--hard", old[0])
				git(t, ws, "checkout", "-q", "-b", "side")
				work(t, ws, "side")
				git(t, ws, "checkout", "-q", "fork")
				git(t, ws, "merge", "-q", "--no-ff", "-m", "a merge", "side")
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ws, parent, head := ownBaseRepo(t, func(ws string, old []string) { tc.build(t, ws, old) })
			want := forkspace.GitOut(ws, "merge-base", parent, head)
			if tc.base != "" {
				want = forkspace.GitOut(ws, "rev-parse", tc.base)
			}
			base, copies, err := ForkOwnBase(ws, parent, head, tc.own)
			if err != nil && tc.orRefused {
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if copies != tc.copies || base != want {
				t.Fatalf("own base = %s after %d copies; want %s after %d", base, copies, want, tc.copies)
			}
		})
	}
}

// A shallow file the box writes at the newest copy hides everything under it from git's own walk.
// The boundary is read from raw objects, so it is the same one, or a refusal.
func TestForkOwnBaseSeesThroughAShallowFile(t *testing.T) {
	ws, parent, head := ownBaseRepo(t, func(ws string, _ []string) {
		writeTaskFile(t, filepath.Join(ws, "fork.txt"), "fork\n")
		git(t, ws, "add", "fork.txt")
		git(t, ws, "commit", "-qm", "work")
	})
	want := forkspace.GitOut(ws, "rev-parse", head+"~1")
	shallow := filepath.Join(ws, ".git", "shallow")
	writeTaskFile(t, shallow, want+"\n")
	base, copies, err := ForkOwnBase(ws, parent, head, nil)
	if err == nil && (copies != 2 || base != want) {
		t.Fatalf("with a shallow file: own base = %s after %d copies; want %s after 2 or a refusal", base, copies, want)
	}
	if err := os.Remove(shallow); err != nil {
		t.Fatal(err)
	}
}
