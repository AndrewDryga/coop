package forkspace

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

// withheldProject has a commit without pictures on main, and helpers that commit a file and ask whether the
// project withholds a payload.
func withheldProject(t *testing.T) (repo string, git func(...string), commit func(name, data string) string, withheld func(string) bool) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo, git = gitrepo.NewCommitted(t)
	commit = func(name, data string) string {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, name), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
		git("add", name)
		git("commit", "-qm", name)
		return GitOut(repo, "rev-parse", "HEAD")
	}
	commit(".gitattributes", "*.bin filter=lfs -text\n")
	return repo, git, commit, func(oid string) bool {
		t.Helper()
		listed, err := readWithheldLFS(t.Context(), repo)
		if err != nil {
			t.Fatal(err)
		}
		return listed.has(oid)
	}
}

// boxOf is a private copy without payloads.
func boxOf(t *testing.T) string {
	t.Helper()
	box, _ := gitrepo.NewCommitted(t)
	return box
}

func saveFromBox(t *testing.T, repo, box string, files ...string) {
	t.Helper()
	open, err := OpenWithheldLFS(t.Context(), repo)
	if err != nil {
		t.Fatal(err)
	}
	var saves []LFSSave
	for _, data := range files {
		saves = append(saves, LFSSave{Start: []byte(data[:min(len(data), LFSPointerLimit)]), Sum: lfsTestPointer(data).OID})
	}
	if err := open.Save(t.Context(), box, saves...); err != nil {
		t.Fatal(err)
	}
}

// A pointer that a box saved is withheld until the checked-out branch proves that the project had it before.
func TestSavedPointerIsWithheldUnlessEarlierHistoryHasIt(t *testing.T) {
	pointer := lfsTestPointer("another branch's picture")
	text := string(pointer.data)
	t.Run("new", func(t *testing.T) {
		repo, _, commit, withheld := withheldProject(t)
		box := boxOf(t)
		saveFromBox(t, repo, box, text)
		// The person commits what the box saved, and the box saves it again. Neither proves anything.
		commit("a.bin", text)
		saveFromBox(t, repo, box, text)
		if !withheld(pointer.OID) {
			t.Fatal("the box's own pointer counts as the project's")
		}
	})
	t.Run("removed long ago", func(t *testing.T) {
		repo, git, commit, withheld := withheldProject(t)
		commit("a.bin", text)
		git("rm", "-q", "a.bin")
		git("commit", "-qm", "remove")
		saveFromBox(t, repo, boxOf(t), text)
		if withheld(pointer.OID) {
			t.Fatal("an old picture of the project is withheld")
		}
	})
	t.Run("only as text", func(t *testing.T) {
		repo, _, commit, withheld := withheldProject(t)
		commit("notes.txt", text)
		saveFromBox(t, repo, boxOf(t), text)
		if !withheld(pointer.OID) {
			t.Fatal("a file outside Git LFS counts as the project's picture")
		}
	})
	t.Run("another branch", func(t *testing.T) {
		repo, git, commit, withheld := withheldProject(t)
		main := GitOut(repo, "symbolic-ref", "--short", "HEAD")
		git("checkout", "-q", "-b", "other")
		commit("a.bin", text)
		git("checkout", "-q", main)
		saveFromBox(t, repo, boxOf(t), text)
		if !withheld(pointer.OID) {
			t.Fatal("another branch's picture is given to a box on this one")
		}
		git("checkout", "-q", "other")
		if withheld(pointer.OID) {
			t.Fatal("the branch's own picture is withheld")
		}
		git("checkout", "-q", main)
		if !withheld(pointer.OID) {
			t.Fatal("a look at the other branch ended the record")
		}
		git("-c", "user.name=t", "-c", "user.email=t@t", "merge", "-q", "--no-ff", "-m", "merge", "other")
		if withheld(pointer.OID) {
			t.Fatal("a merged picture is withheld")
		}
	})
	// co:op's own review branch has a fork's commits, and a pushed one comes back as a remote-tracking branch.
	for _, ref := range []string{"refs/heads/review/perf", "refs/remotes/origin/perf"} {
		t.Run(ref, func(t *testing.T) {
			repo, git, commit, withheld := withheldProject(t)
			main := GitOut(repo, "symbolic-ref", "--short", "HEAD")
			git("checkout", "-q", "--detach")
			tip := commit("a.bin", text)
			git("update-ref", ref, tip)
			git("checkout", "-q", main)
			saveFromBox(t, repo, boxOf(t), text)
			git("merge", "-q", "--ff-only", tip)
			if !withheld(pointer.OID) {
				t.Fatal("a box's own commit counts as the project's")
			}
		})
	}
}

// The person has a local branch with a fork's commits, and then the fork lands. Those commits came from a box.
func TestLandedCommitsDoNotProveTheirOwnPointer(t *testing.T) {
	pointer := lfsTestPointer("another branch's picture")
	for _, saved := range []bool{false, true} {
		t.Run(map[bool]string{false: "first named by the land", true: "saved before"}[saved], func(t *testing.T) {
			repo, git, commit, withheld := withheldProject(t)
			main, from := GitOut(repo, "symbolic-ref", "--short", "HEAD"), GitOut(repo, "rev-parse", "HEAD")
			git("checkout", "-q", "-b", "look")
			tip := commit("a.bin", string(pointer.data))
			git("checkout", "-q", main)
			if saved {
				saveFromBox(t, repo, boxOf(t), string(pointer.data))
			}
			fork := filepath.Join(t.TempDir(), "fork")
			git("clone", "-q", "--no-checkout", repo, fork)
			if err := WithholdAbsentLFS(t.Context(), fork, repo, from, tip); err != nil {
				t.Fatal(err)
			}
			git("merge", "-q", "--ff-only", tip)
			if !withheld(pointer.OID) {
				t.Fatal("the landed commit proves its own pointer")
			}
		})
	}
}

// The person committed what a box saved, and then a fork names the same payload. The person's commit is older
// than the fork's, and still a box's.
func TestLandKeepsWhatABoxSavedBefore(t *testing.T) {
	pointer := lfsTestPointer("another branch's picture")
	repo, git, commit, withheld := withheldProject(t)
	saveFromBox(t, repo, boxOf(t), string(pointer.data))
	from := commit("a.bin", string(pointer.data))
	tip := commit("b.bin", string(pointer.data))
	git("reset", "-q", "--hard", from)
	fork := filepath.Join(t.TempDir(), "fork")
	git("clone", "-q", "--no-checkout", repo, fork)
	if err := WithholdAbsentLFS(t.Context(), fork, repo, from, tip); err != nil {
		t.Fatal(err)
	}
	if !withheld(pointer.OID) {
		t.Fatal("the committed pointer of a box proves itself")
	}
}

// A fork can restore a picture too, from any commit of the branch that it lands on.
func TestForkRestoresAnOldPicture(t *testing.T) {
	pointer := lfsTestPointer("the project's old picture")
	repo, git, commit, withheld := withheldProject(t)
	commit("a.bin", string(pointer.data))
	git("rm", "-q", "a.bin")
	git("commit", "-qm", "remove")
	from := GitOut(repo, "rev-parse", "HEAD")
	tip := commit("b.bin", string(pointer.data))
	git("reset", "-q", "--hard", from)
	fork := filepath.Join(t.TempDir(), "fork")
	git("clone", "-q", "--no-checkout", repo, fork)
	if err := WithholdAbsentLFS(t.Context(), fork, repo, from, tip); err != nil {
		t.Fatal(err)
	}
	if withheld(pointer.OID) {
		t.Fatal("the restored picture is withheld")
	}
}

func TestSavedContentsEndTheRecord(t *testing.T) {
	const payload = "a picture the box drew"
	pointer := lfsTestPointer(payload)
	for _, how := range []string{"as the file", "in its Git LFS store"} {
		t.Run(how, func(t *testing.T) {
			repo, _, _, withheld := withheldProject(t)
			box := boxOf(t)
			saveFromBox(t, repo, box, string(pointer.data))
			if !withheld(pointer.OID) {
				t.Fatal("not withheld")
			}
			object := filepath.Join(box, ".git", lfsMetadataObjectPath(pointer.OID))
			if err := os.MkdirAll(filepath.Dir(object), 0o755); err != nil {
				t.Fatal(err)
			}
			// A file in the payload's place that is not the payload shows nothing.
			if err := os.WriteFile(object, []byte("xxxxxxxxxxxxxxxxxxxxxx"), 0o644); err != nil {
				t.Fatal(err)
			}
			saveFromBox(t, repo, box, string(pointer.data), "another file")
			if !withheld(pointer.OID) {
				t.Fatal("a wrong payload ended the record")
			}
			if how == "as the file" {
				saveFromBox(t, repo, box, payload)
			} else {
				if err := os.WriteFile(object, []byte(payload), 0o644); err != nil {
					t.Fatal(err)
				}
				saveFromBox(t, repo, box, string(pointer.data))
			}
			if withheld(pointer.OID) {
				t.Fatal("the box has the contents, and they stay withheld")
			}
		})
	}
}

// Git LFS reads more forms of a pointer than co:op, also with blank space around one.
func TestSavedPointerInEveryFormIsWithheld(t *testing.T) {
	pointer := lfsTestPointer("another branch's picture")
	text := string(pointer.data)
	repo, _, _, withheld := withheldProject(t)
	box := boxOf(t)
	for name, form := range map[string]string{
		"crlf":      strings.ReplaceAll(text, "\n", "\r\n"),
		"extension": strings.Replace(text, "oid ", "ext-0-foo sha256:"+strings.Repeat("0", 64)+"\noid ", 1),
		"padded":    "\n" + text + strings.Repeat(" ", 4096),
		"old":       strings.Replace(text, "git-lfs", "hawser", 1),
		"uppercase": strings.Replace(text, pointer.OID, strings.ToUpper(pointer.OID), 1),
	} {
		saveFromBox(t, repo, box, form)
		if !withheld(pointer.OID) {
			t.Errorf("%s: not withheld", name)
		}
		if err := changeWithheldLFS(t.Context(), repo, func(listed map[string][]string) error { clear(listed); return nil }); err != nil {
			t.Fatal(err)
		}
	}
	saveFromBox(t, repo, t.TempDir(), text) // a service's copy has no .git folder
	if !withheld(pointer.OID) {
		t.Error("a box without a store: not withheld")
	}
	if err := changeWithheldLFS(t.Context(), repo, func(listed map[string][]string) error { clear(listed); return nil }); err != nil {
		t.Fatal(err)
	}
	saveFromBox(t, repo, box, "Read https://git-lfs.github.com/spec/v1 about\n"+text)
	if withheld(pointer.OID) {
		t.Error("text about a pointer is on record")
	}
}

// A person's release holds when a box names the payload again, in a file, a landed commit or a fork.
func TestReleasedPayloadStaysReleased(t *testing.T) {
	pointer := lfsTestPointer("another branch's picture")
	text := string(pointer.data)
	repo, git, _, withheld := withheldProject(t)
	fork := filepath.Join(t.TempDir(), "fork")
	git("clone", "-q", repo, fork)
	box := boxOf(t)
	saveFromBox(t, repo, box, text)
	if !withheld(pointer.OID) {
		t.Fatal("not withheld")
	}
	if err := ReleaseWithheldLFS(t.Context(), repo, pointer.OID); err != nil {
		t.Fatal(err)
	}
	saveFromBox(t, repo, box, text, "\n"+text)
	if withheld(pointer.OID) {
		t.Error("a save undoes the release")
	}
	if err := os.WriteFile(filepath.Join(fork, "a.bin"), []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	from := GitOut(fork, "rev-parse", "HEAD")
	git("-C", fork, "add", "a.bin")
	git("-C", fork, "commit", "-qm", "picture")
	if err := WithholdAbsentLFS(t.Context(), fork, repo, from, GitOut(fork, "rev-parse", "HEAD")); err != nil {
		t.Fatal(err)
	}
	if withheld(pointer.OID) {
		t.Error("a landed commit undoes the release")
	}
	// Another hash is a decision of its own.
	other := lfsTestPointer("a third picture")
	saveFromBox(t, repo, box, string(other.data))
	if !withheld(other.OID) || withheld(pointer.OID) {
		t.Errorf("withheld: the other %t, the released %t", withheld(other.OID), withheld(pointer.OID))
	}
}

// Git LFS fills a pointer with any number of blank characters after it.
func TestPointerWithALongBlankEndIsPointedTo(t *testing.T) {
	pointer := lfsTestPointer("another branch's picture")
	repo, _, commit, _ := withheldProject(t)
	saveFromBox(t, repo, boxOf(t), string(pointer.data))
	open, err := OpenWithheldLFS(t.Context(), repo)
	if err != nil {
		t.Fatal(err)
	}
	for blanks, want := range map[int]string{
		3000:                strings.Repeat("\n", 3000),
		lfsPointerBlobLimit: "", // too long to keep
	} {
		commit("a.bin", string(pointer.data)+strings.Repeat("\n", blanks))
		if got, err := open.Pointer(t.Context(), "a.bin", pointer.OID); err != nil || string(got) != string(pointer.data)+want {
			t.Errorf("%d blanks: %d bytes, %v", blanks, len(got), err)
		}
		if on, err := open.WithholdsAt(t.Context(), "a.bin", pointer.Size); err != nil || !on {
			t.Errorf("%d blanks: WithholdsAt = %t, %v", blanks, on, err)
		}
	}
	commit("a.bin", strings.Repeat("no pointer ", 100_000))
	if got, err := open.Pointer(t.Context(), "a.bin", pointer.OID); err != nil || got != nil {
		t.Errorf("a large text: %d bytes, %v", len(got), err)
	}
}

// A repository inside the folder names its files in its own commits.
func TestNestedRepositoryFilesArePointedTo(t *testing.T) {
	const payload = "another branch's picture"
	pointer := lfsTestPointer(payload)
	for _, listed := range []string{"folder", "nested"} {
		t.Run(listed, func(t *testing.T) {
			repo, _, _, _ := withheldProject(t)
			nested := filepath.Join(repo, "lib", "art")
			if err := os.MkdirAll(filepath.Join(nested, "deep"), 0o755); err != nil {
				t.Fatal(err)
			}
			inner, git := gitrepo.NewCommitted(t)
			if err := os.WriteFile(filepath.Join(inner, ".gitattributes"), []byte("*.bin filter=lfs -text\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(inner, "deep"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(inner, "deep", "a.bin"), pointer.data, 0o644); err != nil {
				t.Fatal(err)
			}
			git("add", "-A")
			git("commit", "-qm", "picture")
			if err := os.Rename(filepath.Join(inner, ".git"), filepath.Join(nested, ".git")); err != nil {
				t.Fatal(err)
			}
			project := map[string]string{"folder": repo, "nested": nested}[listed]
			if err := changeWithheldLFS(t.Context(), project, func(withheld map[string][]string) error {
				withheld[pointer.OID] = nil
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			files, err := OpenWithheldFiles(t.Context(), repo, true)
			if err != nil {
				t.Fatal(err)
			}
			name := filepath.Join("lib", "art", "deep", "a.bin")
			if any, err := files.Any(t.Context(), name); err != nil || !any {
				t.Fatalf("Any = %t, %v", any, err)
			}
			if got, err := files.Pointer(t.Context(), name, pointer.OID); err != nil || !slices.Equal(got, pointer.data) {
				t.Fatalf("Pointer = %q, %v", got, err)
			}
			if got, err := files.Pointer(t.Context(), "a.bin", pointer.OID); err != nil || got != nil {
				t.Fatalf("a file of the folder itself = %q, %v", got, err)
			}
		})
	}
}

// co:op refuses to run Git in some nested repositories. A copy of the folder still works, except for a file
// that the folder's record names: co:op cannot tell whether that one is the box's pointer.
func TestNestedRepositoryWithoutHostGit(t *testing.T) {
	pointer := lfsTestPointer("another branch's picture")
	repo, _, _, _ := withheldProject(t)
	if err := os.MkdirAll(filepath.Join(repo, "lib"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "lib", ".git"), []byte("gitdir: /nowhere\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	files, err := OpenWithheldFiles(t.Context(), repo, true)
	if err != nil {
		t.Fatal(err)
	}
	name := filepath.Join("lib", "a.bin")
	if any, err := files.Any(t.Context(), name); err != nil || any {
		t.Fatalf("Any = %t, %v", any, err)
	}
	saveFromBox(t, repo, boxOf(t), string(pointer.data))
	if got, err := files.Pointer(t.Context(), name, lfsTestPointer("another file").OID); err != nil || got != nil {
		t.Fatalf("an unlisted file = %q, %v", got, err)
	}
	if _, err := files.Pointer(t.Context(), name, pointer.OID); err == nil {
		t.Fatal("a listed payload goes to the copy")
	}
}
