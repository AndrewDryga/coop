package box

import (
	"os"
	"path/filepath"
	"testing"
)

func TestEditorMergesIndependentSaves(t *testing.T) {
	host, work, stage, git := sourcePair(t)
	const base = "one\ntwo\nthree\nfour\nfive\n"
	putHostFile(t, host, "shared", base, 0644)
	git("add", "shared")
	git("commit", "-qm", "shared", "--only", "shared")
	e := seedSourcePair(t, host, work, stage)
	e.editor = true
	e.conflicts = map[string]bool{}
	w := sourceWatch{edits: e, last: e.first, pending: map[string]bool{}}
	scan := func() {
		t.Helper()
		if err := w.scan(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	both := func(want string) {
		t.Helper()
		assertSource(t, host, "shared", want)
		assertSource(t, work, "shared", want)
		if e.conflicts["shared"] {
			t.Fatal("an independent change stayed behind")
		}
	}
	const first = "ONE\ntwo\nthree\nfour\nfive\n"
	const last = "one\ntwo\nthree\nfour\nFIVE\n"
	putHostFile(t, host, "shared", first, 0644)
	git("add", "shared")
	putHostFile(t, work, "shared", last, 0644)
	git("-C", work, "add", "shared")
	scan()
	both("ONE\ntwo\nthree\nfour\nFIVE\n")
	// The last shared version is in neither index or commit.
	putHostFile(t, host, "shared", "ONE\nTWO\nthree\nfour\nFIVE\n", 0644)
	putHostFile(t, work, "shared", "ONE\ntwo\nthree\nFOUR\nFIVE\n", 0644)
	scan()
	both("ONE\nTWO\nthree\nFOUR\nFIVE\n")
	if err := os.Chmod(filepath.Join(host, "shared"), 0755); err != nil {
		t.Fatal(err)
	}
	putHostFile(t, work, "shared", "changed", 0644)
	scan()
	both("changed")
	for _, root := range []string{host, work} {
		if info, err := os.Stat(filepath.Join(root, "shared")); err != nil || info.Mode().Perm() != 0755 {
			t.Fatalf("executable mode: %v %v", info, err)
		}
	}
	if localFixtureGit(t, host, "show", ":shared")+"\n" != first || localFixtureGit(t, work, "show", ":shared")+"\n" != last {
		t.Fatal("changed staged content")
	}
	putHostFile(t, host, "shared", "mine", 0755)
	putHostFile(t, work, "shared", "theirs", 0755)
	scan()
	assertSource(t, host, "shared", "mine")
	assertSource(t, work, "shared", "theirs")
	if !e.conflicts["shared"] {
		t.Fatal("lost a competing change")
	}
}

func TestEditorMergesFromStartingIndex(t *testing.T) {
	cfg, rt, spec := editorFixture(t)
	host := spec.Repo
	const base = "one\ntwo\nthree\nfour\nfive\n"
	const first = "ONE\ntwo\nthree\nfour\nfive\n"
	const last = "one\ntwo\nthree\nfour\nFIVE\n"
	for _, name := range []string{"shared", "unverified"} {
		putHostFile(t, host, name, base, 0644)
	}
	localFixtureGit(t, host, "add", "shared", "unverified")
	putHostFile(t, host, "unverified", "unsaved\n", 0644)
	g, run, _, err := OpenSessionCheckout(cfg, rt, spec, SessionCheckpoint{})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	if e := g.draft.edits; string(e.mergeBaseText(t.Context(), "shared", e.Common["shared"].Sum)) != base {
		t.Fatal("missing staged base on first open")
	}
	if err := g.PublishSession(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := g.ContinueSession(t.Context()); err != nil {
		t.Fatal(err)
	}
	e := g.draft.edits
	e.editor = true
	e.conflicts = map[string]bool{}
	w := sourceWatch{edits: e, last: e.first, pending: map[string]bool{}}
	// Both sides stage their first edit before the watcher sees either.
	changes := map[string]string{host: first, run.Repo: last}
	for root, text := range changes {
		putHostFile(t, root, "shared", text, 0644)
		putHostFile(t, root, "unverified", text, 0644)
		localFixtureGit(t, root, "add", "shared", "unverified")
	}
	if err := w.scan(t.Context()); err != nil {
		t.Fatal(err)
	}
	for root, text := range changes {
		assertSource(t, root, "shared", "ONE\ntwo\nthree\nfour\nFIVE\n")
		assertSource(t, root, "unverified", text)
		if localFixtureGit(t, root, "show", ":shared")+"\n" != text {
			t.Fatal("changed staged content")
		}
	}
	if e.conflicts["shared"] || !e.conflicts["unverified"] {
		t.Fatalf("held files: %v", e.conflicts)
	}
}

func TestEditorFollowsCommitBesideUnsavedEdit(t *testing.T) {
	cfg, rt, spec := editorFixture(t)
	host := spec.Repo
	putHostFile(t, host, "shared", "one\ntwo\nthree\nfour\nfive\n", 0644)
	localFixtureGit(t, host, "add", "shared")
	localFixtureGit(t, host, "commit", "-qm", "shared", "--only", "shared")
	e, err := OpenEditorCheckout(cfg, rt, spec, "")
	if err != nil {
		t.Fatal(err)
	}
	work := e.Workspace()
	putHostFile(t, work, "source", "private", 0644)
	localFixtureGit(t, work, "commit", "-qm", "private", "--only", "source")
	putHostFile(t, work, "shared", "one\ntwo\nthree\nfour\nunsaved\n", 0644)
	putHostFile(t, host, "shared", "ONE\ntwo\nthree\nfour\nfive\n", 0644)
	dir := t.TempDir()
	putHostFile(t, dir, "part", "ONE\ntwo\nthree\nfour\nfive\n", 0644)
	blob := localFixtureGit(t, host, "hash-object", "-w", filepath.Join(dir, "part"))
	localFixtureGit(t, host, "update-index", "--cacheinfo", "100644,"+blob+",shared")
	tree := localFixtureGit(t, host, "write-tree")
	localFixtureGit(t, host, "update-ref", "HEAD", localFixtureGit(t, host, "commit-tree", tree, "-p", "HEAD", "-m", "top of shared"))
	g, err := e.Stop(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	if err := g.PublishSession(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, root := range []string{host, work} {
		assertSource(t, root, "shared", "ONE\ntwo\nthree\nfour\nunsaved\n")
		for _, rev := range []string{"HEAD:shared", ":shared"} {
			if got := localFixtureGit(t, root, "show", rev); got != "ONE\ntwo\nthree\nfour\nfive" {
				t.Fatalf("%s: %q", rev, got)
			}
		}
	}
}

func TestEditorMergeRacingSave(t *testing.T) {
	for _, side := range []string{"editor", "project", "between", "same draft"} {
		t.Run(side, func(t *testing.T) {
			host, work, stage, git := sourcePair(t)
			putHostFile(t, host, "shared", "one\ntwo\nthree\n", 0644)
			git("add", "shared")
			git("commit", "-qm", "shared", "--only", "shared")
			e := seedSourcePair(t, host, work, stage)
			e.editor = true
			e.conflicts = map[string]bool{}
			w := sourceWatch{edits: e, last: e.first, pending: map[string]bool{}}
			scan := func() {
				t.Helper()
				if err := w.scan(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			first, middle, last := "ONE\n", "two\n", "THREE\n"
			if side == "same draft" {
				middle = "TWO\n"
				for _, dir := range []string{host, work} {
					putHostFile(t, dir, "shared", "one\n"+middle+"three\n", 0644)
				}
				scan()
			}
			putHostFile(t, host, "shared", first+middle+"three\n", 0644)
			putHostFile(t, work, "shared", "one\n"+middle+last, 0644)
			steps := 0
			hostFilePublishStep = func(step string, _ *os.File, name string) error {
				if step != "displaced" || name != "shared" {
					return nil
				}
				steps++
				var dir, data string
				switch {
				case side == "editor" && steps == 1:
					last = "THREE2\n"
					dir, data = work, "one\n"+middle+last
				case side == "project" && steps == 2, side == "between" && steps == 1:
					first = "ONE2\n"
					dir, data = host, first+middle+"three\n"
				default:
					return nil
				}
				putHostFile(t, dir, "temp", data, 0644)
				return os.Rename(filepath.Join(dir, "temp"), filepath.Join(dir, name))
			}
			defer func() { hostFilePublishStep = nil }()
			scan()
			scan()
			if steps < 2 {
				t.Fatal("missed replacement")
			}
			for _, dir := range []string{host, work} {
				assertSource(t, dir, "shared", first+middle+last)
			}
		})
	}
}
