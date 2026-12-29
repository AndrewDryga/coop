package box

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func spelledIn(t *testing.T, dir, name string) string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(dir, filepath.Dir(name)))
	if err != nil {
		t.Fatal(err)
	}
	var found []string
	for _, entry := range entries {
		if strings.EqualFold(entry.Name(), filepath.Base(name)) {
			found = append(found, entry.Name())
		}
	}
	return strings.Join(found, " ")
}

// A disk that folds letter case opens either spelling, so only the folder
// listing shows a rename. The file must keep syncing under the new name.
func TestSourceWatchCaseOnlyRename(t *testing.T) {
	for _, tc := range []struct {
		name          string
		toHost, saved bool
	}{{"host", false, false}, {"host and a save", false, true}, {"work", true, false}, {"work and a save", true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			host, work, stage, _ := sourcePair(t)
			if !foldsCase(filepath.Join(host, "source")) {
				t.Skip("requires a disk that folds letter case")
			}
			e := seedSourcePair(t, host, work, stage)
			e.editor, e.conflicts = true, map[string]bool{}
			w := sourceWatch{edits: e, last: e.first, pending: map[string]bool{}}
			_, indexes, err := e.observeIndexes(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			scan := func(from, to, want string) {
				t.Helper()
				for range 2 { // the second scan settles names this one wrote
					if err := w.exchange(t.Context()); err != nil {
						t.Fatal(err)
					}
				}
				if len(e.conflicts) != 0 || len(w.pending) != 0 {
					t.Fatalf("held: %v %v", e.conflicts, w.pending)
				}
				assertSource(t, from, "source", want)
				assertSource(t, to, "source", want)
			}
			from, to := host, work
			if tc.toHost {
				from, to = work, host
			}
			want := "start"
			if err := os.Rename(filepath.Join(from, "source"), filepath.Join(from, "Source")); err != nil {
				t.Fatal(err)
			}
			if tc.saved {
				want = "renamed and saved"
				putHostFile(t, from, "Source", want, 0644)
			}
			scan(from, to, want)
			for _, dir := range []string{host, work} {
				if got := spelledIn(t, dir, "source"); got != "Source" {
					t.Fatalf("spelled %q", got)
				}
			}
			putHostFile(t, to, "Source", "reply", 0644)
			scan(to, from, "reply")
			putHostFile(t, from, "Source", "again", 0644)
			scan(from, to, "again")
			before := e.Common["source"]
			if err := w.scan(t.Context()); err != nil || w.transferred || e.Common["source"] != before {
				t.Fatal("an idle scan moved the file again", err)
			}
			// The saved baseline must still know the file, also when it is renamed back.
			e.close()
			again, err := openSourceEdits(t.Context(), host, work, stage, nil, nil, true)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(again.close)
			again.editor = true
			if err := os.Rename(filepath.Join(from, "Source"), filepath.Join(from, "SOURCE")); err != nil {
				t.Fatal(err)
			}
			putHostFile(t, from, "SOURCE", "parked", 0644)
			stop, err := again.watch(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if err := stop(); err != nil || len(again.conflicts) != 0 {
				t.Fatal(err, again.conflicts)
			}
			assertSource(t, to, "source", "parked")
			if got := spelledIn(t, to, "source"); got != "SOURCE" {
				t.Fatalf("spelled %q after a resume", got)
			}
			if err := os.Remove(filepath.Join(to, "SOURCE")); err != nil {
				t.Fatal(err)
			}
			stop, err = again.watch(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if err := stop(); err != nil {
				t.Fatal(err)
			}
			if got := spelledIn(t, from, "source"); got != "" {
				t.Fatalf("a deletion left %q", got)
			}
			if _, now, err := again.observeIndexes(t.Context()); err != nil || !reflect.DeepEqual(now, indexes) {
				t.Fatal("changed a Git index", err)
			}
		})
	}
}

// Two different new spellings are not mirrored, nor one of a folder with a
// file sync does not carry, here src/.gitignore. The bytes still sync, and an
// overlapping edit still keeps both versions.
func TestSourceWatchCompetingCaseRenames(t *testing.T) {
	host, work, stage, _ := sourcePair(t)
	if !foldsCase(filepath.Join(host, "source")) {
		t.Skip("requires a disk that folds letter case")
	}
	e := seedSourcePair(t, host, work, stage)
	e.editor, e.conflicts = true, map[string]bool{}
	w := sourceWatch{edits: e, last: e.first, pending: map[string]bool{}}
	for _, move := range [][3]string{{host, "source", "Source"}, {work, "source", "SOURCE"}, {host, "src", "Src"}} {
		if err := os.Rename(filepath.Join(move[0], move[1]), filepath.Join(move[0], move[2])); err != nil {
			t.Fatal(err)
		}
	}
	exchange := func() {
		t.Helper()
		if err := w.exchange(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	exchange()
	if a, b, c := spelledIn(t, host, "source"), spelledIn(t, work, "source"), spelledIn(t, work, "src"); a != "Source" || b != "SOURCE" || c != "src" {
		t.Fatalf("spelled %q, %q and %q", a, b, c)
	}
	putHostFile(t, host, "Source", "host", 0644)
	putHostFile(t, host, "Src/draft", "folder", 0644)
	exchange()
	assertSource(t, work, "SOURCE", "host")
	assertSource(t, work, "src/draft", "folder")
	putHostFile(t, host, "Source", "one", 0644)
	putHostFile(t, work, "SOURCE", "two", 0644)
	exchange()
	if !e.conflicts["source"] || len(e.conflicts) != 1 {
		t.Fatalf("conflicts %v", e.conflicts)
	}
	assertSource(t, host, "Source", "one")
	assertSource(t, work, "SOURCE", "two")
	putHostFile(t, work, "SOURCE", "one", 0644)
	exchange()
	if len(e.conflicts) != 0 {
		t.Fatalf("a settled conflict stayed: %v", e.conflicts)
	}
}

// A folder's new spelling reaches the other side with its files.
func TestSourceWatchCaseOnlyFolderRename(t *testing.T) {
	for _, toHost := range []bool{false, true} {
		t.Run(fmt.Sprintf("to host %t", toHost), func(t *testing.T) {
			host, work, stage, _ := sourcePair(t)
			if !foldsCase(filepath.Join(host, "source")) {
				t.Skip("requires a disk that folds letter case")
			}
			for _, name := range []string{"docs/a", "docs/deep/b", "docs/deep/c", "hidden/a", "late/a"} {
				putHostFile(t, host, name, "start", 0644)
			}
			putHostFile(t, host, ".coopignore", "/Hidden/secret\n", 0600)
			e := seedSourcePair(t, host, work, stage)
			e.editor, e.conflicts = true, map[string]bool{}
			w := sourceWatch{edits: e, last: e.first, pending: map[string]bool{}}
			from, to := host, work
			if toHost {
				from, to = work, host
			}
			rename := func(dir, a, b string) {
				t.Helper()
				if err := os.Rename(filepath.Join(dir, a), filepath.Join(dir, b)); err != nil {
					t.Fatal(err)
				}
			}
			scan := func() {
				t.Helper()
				for range 2 { // the second scan settles names this one wrote
					if err := w.scan(t.Context()); err != nil {
						t.Fatal(err)
					}
				}
				if len(e.conflicts) != 0 || len(w.pending) != 0 {
					t.Fatalf("held: %v %v", e.conflicts, w.pending)
				}
				if err := w.scan(t.Context()); err != nil || w.transferred {
					t.Fatal("an idle scan moved a file", err)
				}
			}
			spelled := func(want ...string) {
				t.Helper()
				for _, dir := range []string{host, work} {
					for _, name := range want {
						if got := spelledIn(t, dir, name); got != filepath.Base(name) {
							t.Fatalf("%s spells %s %q", dir, name, got)
						}
					}
				}
			}
			rename(from, "docs", "Docs")
			rename(from, "Docs/deep", "Docs/Deep")
			rename(from, "Docs/Deep/b", "Docs/Deep/B")
			putHostFile(t, from, "Docs/Deep/c", "saved", 0644)
			scan()
			spelled("Docs", "Docs/Deep", "Docs/Deep/B", "Docs/Deep/c")
			assertSource(t, to, "Docs/Deep/c", "saved")
			putHostFile(t, to, "Docs/Deep/B", "reply", 0644)
			scan()
			assertSource(t, from, "Docs/Deep/B", "reply")
			rename(to, "Docs", "docs")
			scan()
			spelled("docs", "docs/Deep")
			for _, name := range []string{"docs/a", "docs/Deep/B", "docs/Deep/c"} {
				if err := os.Remove(filepath.Join(from, name)); err != nil {
					t.Fatal(err)
				}
			}
			scan()
			assertSource(t, to, "docs/a", "")
			// The new spelling would show a file the rules hide by name.
			putHostFile(t, to, "hidden/secret", "secret", 0600)
			rename(from, "hidden", "Hidden")
			putHostFile(t, from, "Hidden/a", "still synced", 0644)
			scan()
			putHostFile(t, from, "Hidden/New", "new", 0644)
			scan()
			assertSource(t, to, "hidden/New", "new")
			if got := spelledIn(t, from, "hidden"); got != "Hidden" {
				t.Fatalf("undid a rename the other side could not take: %q", got)
			}
			assertSource(t, to, "hidden/a", "still synced")
			if got := spelledIn(t, to, "hidden"); got != "hidden" {
				t.Fatalf("renamed a folder with a hidden file: %q", got)
			}
			if err := os.Remove(filepath.Join(to, "hidden/secret")); err != nil {
				t.Fatal(err)
			}
			scan()
			spelled("Hidden")
			// A file added with the rename does not stand in its way.
			rename(from, "late", "Late")
			putHostFile(t, from, "Late/Added", "new", 0644)
			scan()
			spelled("Late", "Late/Added")
		})
	}
}

// A hidden file that appears while its folder gets a new spelling must not
// come out under a path the rules do not know.
func TestSourceFolderRenameChecksAgain(t *testing.T) {
	host, work, stage, _ := sourcePair(t)
	if !foldsCase(filepath.Join(host, "source")) {
		t.Skip("requires a disk that folds letter case")
	}
	putHostFile(t, host, "docs/a", "start", 0644)
	e := seedSourcePair(t, host, work, stage)
	if err := os.Rename(filepath.Join(work, "docs"), filepath.Join(work, "Docs")); err != nil {
		t.Fatal(err)
	}
	allowed := func(name string) bool { return e.authority.allows(name) }
	valid := func() bool { // the last question before the rename
		putHostFile(t, host, "docs/.env", "secret", 0600)
		return true
	}
	e.mirrorFolders("docs/a", map[string]bool{}, allowed, valid)
	if got := spelledIn(t, host, "docs"); got != "docs" {
		t.Fatalf("a folder with a hidden file is spelled %q", got)
	}
	assertSource(t, host, "docs/.env", "secret")
	if err := os.Remove(filepath.Join(host, "docs/.env")); err != nil {
		t.Fatal(err)
	}
	e.mirrorFolders("docs/a", map[string]bool{}, allowed, func() bool { return true })
	if got := spelledIn(t, host, "docs"); got != "Docs" {
		t.Fatalf("the folder is spelled %q after the hidden file went", got)
	}
}

// A hide rule with a wildcard matches by case. When the rename back fails, it
// does not match the file's new path. Nothing in the folder may sync until that is over.
func TestSourceFolderRenameBackFails(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can rename in a read-only folder")
	}
	for _, scenario := range []string{"rename back works later", "hidden file goes"} {
		t.Run(scenario, func(t *testing.T) {
			host, work, stage, _ := sourcePair(t)
			if !foldsCase(filepath.Join(host, "source")) {
				t.Skip("requires a disk that folds letter case")
			}
			putHostFile(t, host, ".coopignore", "/top/docs/sec*\n", 0600)
			putHostFile(t, host, "top/docs/a", "start", 0644)
			e := seedSourcePair(t, host, work, stage)
			e.editor, e.conflicts = true, map[string]bool{}
			w := sourceWatch{edits: e, last: e.first, pending: map[string]bool{}}
			if err := w.exchange(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(filepath.Join(work, "top/docs"), filepath.Join(work, "top/Docs")); err != nil {
				t.Fatal(err)
			}
			top := filepath.Join(host, "top")
			t.Cleanup(func() { _ = os.Chmod(top, 0755) })
			allowed := func(name string) bool {
				if spelledIn(t, host, "top/docs") == "Docs" { // between the two renames
					if err := os.Chmod(top, 0500); err != nil {
						t.Fatal(err)
					}
				}
				return e.authority.allows(name)
			}
			e.mirrorFolders("top/docs/a", map[string]bool{}, allowed, func() bool {
				putHostFile(t, host, "top/docs/secret", "hidden", 0600)
				for i := range 9 { // sync carries these, so they stop keeping the folder's name
					putHostFile(t, host, fmt.Sprintf("top/docs/new%d", i), "new", 0644)
				}
				return true
			})
			if got := spelledIn(t, host, "top/docs"); got != "Docs" {
				t.Fatalf("the rename back worked: %q", got)
			}
			putHostFile(t, work, "top/Docs/a", "agent", 0644)
			for range 3 {
				if err := w.exchange(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			assertSource(t, work, "top/Docs/secret", "")
			assertSource(t, host, "top/Docs/a", "start")
			if e.held.files["top/docs"] != heldFolder {
				t.Fatalf("held: %v", e.held.files)
			}
			want := "docs"
			if scenario == "hidden file goes" {
				want = "Docs"
				if err := os.Remove(filepath.Join(host, "top/Docs/secret")); err != nil {
					t.Fatal(err)
				}
			} else if err := os.Chmod(top, 0755); err != nil {
				t.Fatal(err)
			}
			for range 3 {
				if err := w.exchange(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			if got := spelledIn(t, host, "top/docs"); got != want {
				t.Fatalf("the folder is spelled %q", got)
			}
			assertSource(t, work, "top/Docs/secret", "")
			assertSource(t, host, "top/docs/a", "agent")
			assertSource(t, work, "top/docs/new0", "new")
			if len(e.held.files) != 0 {
				t.Fatalf("still held: %v", e.held.files)
			}
		})
	}
}

// A hold ends with the hidden file or its old path, not with the process or
// the baseline that found it.
func TestSourceStrandedFolderSurvivesReopening(t *testing.T) {
	for _, resume := range []bool{true, false} {
		t.Run(fmt.Sprintf("resume %t", resume), func(t *testing.T) {
			host, work, stage, _ := sourcePair(t)
			if !foldsCase(filepath.Join(host, "source")) {
				t.Skip("requires a disk that folds letter case")
			}
			putHostFile(t, host, ".coopignore", "/top/docs/sec*\n", 0600)
			putHostFile(t, host, "top/docs/a", "start", 0644)
			e := seedSourcePair(t, host, work, stage)
			putHostFile(t, host, "top/docs/secret", "hidden", 0600)
			for _, root := range []string{host, work} {
				if err := os.Rename(filepath.Join(root, "top/docs"), filepath.Join(root, "top/Docs")); err != nil {
					t.Fatal(err)
				}
			}
			top := filepath.Join(host, "top")
			t.Cleanup(func() { _ = os.Chmod(top, 0755) })
			if err := os.Chmod(top, 0500); err != nil { // the rename back keeps failing
				t.Fatal(err)
			}
			e.strand("top/docs", strandedEntry{0, "docs", "Docs"})

			// Nothing else is saved before the process ends.
			next, previous := stage, e
			if resume {
				previous = nil
			} else {
				next = t.TempDir()
			}
			e, err := openSourceBaseline(t.Context(), host, work, next, nil, nil, resume, previous, false, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(e.close)
			e.editor, e.conflicts = true, map[string]bool{}
			w := sourceWatch{edits: e, last: e.first, pending: map[string]bool{}}
			scan := func() {
				t.Helper()
				for range 3 {
					if err := w.exchange(t.Context()); err != nil {
						t.Fatal(err)
					}
				}
			}
			putHostFile(t, host, "top/Docs/a", "later", 0644)
			scan()
			assertSource(t, work, "top/Docs/secret", "")
			assertSource(t, work, "top/Docs/a", "start")
			if e.held.files["top/docs"] != heldFolder {
				t.Fatalf("held: %v", e.held.files)
			}
			if err := os.Chmod(top, 0755); err != nil {
				t.Fatal(err)
			}
			scan()
			if got := spelledIn(t, host, "top/docs"); got != "docs" {
				t.Fatalf("the folder is spelled %q", got)
			}
			assertSource(t, work, "top/docs/secret", "")
			assertSource(t, work, "top/docs/a", "later")
			saved, err := readSaveRecord(next)
			if err != nil || len(saved.Stranded) != 0 || len(e.held.files) != 0 {
				t.Fatalf("still held: %v %v %v", saved.Stranded, e.held.files, err)
			}
		})
	}
}

// The hide rules know the folder's first name only. Neither a second failed
// rename nor a name the person gives it may let go of the hidden file.
func TestSourceStrandedFolderKeepsItsFirstName(t *testing.T) {
	for _, scenario := range []string{"failed twice", "person renames it"} {
		t.Run(scenario, func(t *testing.T) {
			host, work, stage, _ := sourcePair(t)
			if !foldsCase(filepath.Join(host, "source")) {
				t.Skip("requires a disk that folds letter case")
			}
			putHostFile(t, host, ".coopignore", "/top/docs/sec*\n", 0600)
			putHostFile(t, host, "top/docs/a", "start", 0644)
			e := seedSourcePair(t, host, work, stage)
			e.editor, e.conflicts = true, map[string]bool{}
			w := sourceWatch{edits: e, last: e.first, pending: map[string]bool{}}
			putHostFile(t, host, "top/docs/secret", "hidden", 0600)
			if err := os.Rename(filepath.Join(host, "top/docs"), filepath.Join(host, "top/DOCS")); err != nil {
				t.Fatal(err)
			}
			e.strand("top/docs", strandedEntry{0, "docs", "Docs"})
			want := "DOCS"
			if scenario == "failed twice" {
				e.strand("top/docs", strandedEntry{0, "Docs", "DOCS"})
				want = "docs"
			}
			scan := func() {
				t.Helper()
				for range 3 {
					if err := w.exchange(t.Context()); err != nil {
						t.Fatal(err)
					}
				}
			}
			scan()
			assertSource(t, work, "top/DOCS/secret", "")
			if got := spelledIn(t, host, "top/docs"); got != want {
				t.Fatalf("the folder is spelled %q", got)
			}
			if held := e.held.files["top/docs"] == heldFolder; held != (want == "DOCS") {
				t.Fatalf("held: %v", e.held.files)
			}
			if err := os.Remove(filepath.Join(host, "top/docs/secret")); err != nil {
				t.Fatal(err)
			}
			putHostFile(t, host, "top/docs/a", "later", 0644)
			scan()
			assertSource(t, work, "top/docs/a", "later")
			if len(e.held.files) != 0 {
				t.Fatalf("still held: %v", e.held.files)
			}
		})
	}
}

// A rename into a hidden name must not carry the file or the name.
func TestSourceWatchCaseRenameIntoHiddenName(t *testing.T) {
	host, work, stage, _ := sourcePair(t)
	if !foldsCase(filepath.Join(host, "source")) {
		t.Skip("requires a disk that folds letter case")
	}
	putHostFile(t, host, ".coopignore", "Source\n", 0600)
	e := seedSourcePair(t, host, work, stage)
	e.editor, e.conflicts = true, map[string]bool{}
	w := sourceWatch{edits: e, last: e.first, pending: map[string]bool{}}
	if err := os.Rename(filepath.Join(host, "source"), filepath.Join(host, "Source")); err != nil {
		t.Fatal(err)
	}
	putHostFile(t, host, "Source", "hidden now", 0644)
	if err := w.exchange(t.Context()); err != nil {
		t.Fatal(err)
	}
	assertSource(t, work, "source", "start")
	if got := spelledIn(t, work, "source"); got != "source" {
		t.Fatalf("spelled %q", got)
	}
}

// Names that differ only in case are two files where the disk says so.
func TestSourceNamesNeedOneEntry(t *testing.T) {
	host, work, stage, _ := sourcePair(t)
	e := seedSourcePair(t, host, work, stage)
	e.Common["other-Name"] = sourceVersion{"sum", 0644}
	putHostFile(t, host, "other-name", "second", 0644)
	putHostFile(t, work, "other-name", "second", 0644)
	if foldsCase(filepath.Join(host, "source")) {
		if got := e.sharedName("other-name"); got != "other-Name" {
			t.Fatalf("folding disk: %q", got)
		}
		return
	}
	e.authority.profile.Fold = true
	e.folded = nil
	if got := e.sharedName("other-name"); got != "other-name" {
		t.Fatalf("joined two files: %q", got)
	}
}

// The index kept across saves must equal one built from the saved names.
func TestSourceNameIndexFollowsSaves(t *testing.T) {
	host, work, stage, _ := sourcePair(t)
	e := seedSourcePair(t, host, work, stage)
	e.authority.profile.Fold = true
	e.editor, e.conflicts = true, map[string]bool{}
	w := sourceWatch{edits: e, last: e.first, pending: map[string]bool{}}
	e.sharedName("unknown")
	for _, step := range []func(){
		func() { putHostFile(t, host, "Added/One", "1", 0644); putHostFile(t, work, "two", "2", 0644) },
		func() { _ = os.Remove(filepath.Join(work, "source")); _ = os.Remove(filepath.Join(host, "two")) },
		func() { putHostFile(t, work, "source", "again", 0644) },
	} {
		step()
		if err := w.exchange(t.Context()); err != nil {
			t.Fatal(err)
		}
		kept := e.folded
		e.folded = nil
		e.sharedName("unknown")
		if len(kept) == 0 || !reflect.DeepEqual(kept, e.folded) {
			t.Fatalf("kept index %v, want %v", kept, e.folded)
		}
	}
}

// Two shared names can fold to one key. Losing one must not lose the other.
func TestSourceNameIndexKeepsTheOtherName(t *testing.T) {
	e := &sourceEdits{}
	e.authority.profile.Fold = true
	version := sourceVersion{"sum", 0644}
	for _, name := range []string{"Read", "read"} {
		e.Common, e.folded = map[string]sourceVersion{"Read": version, "read": version}, nil
		e.sharedName("unknown")
		delete(e.Common, name)
		e.refold([]string{name})
		e.sharedName("unknown")
		for left := range e.Common {
			if got := e.folded["read"]; got != left {
				t.Fatalf("removed %q: the index has %q, want %q", name, got, left)
			}
		}
	}
}
