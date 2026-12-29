package forkspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

// pulledFork is a project whose store holds payload, and a fork of it.
func pulledFork(t *testing.T, payload string) (repo, fork string, git, forkGit func(...string), commit, forkCommit func(name, data string) string) {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	repo, git, commit, _ = withheldProject(t)
	storePayload(t, repo, payload)
	fork, forkGit, forkCommit = newFork(t, repo, "perf")
	return repo, fork, git, forkGit, commit, forkCommit
}

func storePayload(t *testing.T, repository, payload string) {
	t.Helper()
	object := filepath.Join(repository, lfsObjectPath(lfsTestPointer(payload).OID))
	if err := os.MkdirAll(filepath.Dir(object), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(object, []byte(payload), 0o600); err != nil {
		t.Fatal(err)
	}
}

func newFork(t *testing.T, repo, name string) (ws string, git func(...string), commit func(name, data string) string) {
	t.Helper()
	ws, err := Setup(repo, name)
	if err != nil {
		t.Fatal(err)
	}
	git = func(args ...string) {
		t.Helper()
		command := exec.Command("git", append([]string{"-C", ws, "-c", "user.name=t", "-c", "user.email=t@t"}, args...)...)
		command.Env = gitrepo.Environ()
		if out, err := command.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	return ws, git, func(file, data string) string {
		t.Helper()
		if err := os.WriteFile(filepath.Join(ws, file), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
		git("add", file)
		git("commit", "-qm", file)
		return GitOut(ws, "rev-parse", "HEAD")
	}
}

// givesPayload reports whether a new fork gets the payload, and checks that its file agrees.
func givesPayload(t *testing.T, repo, name, payload string) bool {
	t.Helper()
	next, _, _ := newFork(t, repo, name)
	copied, err := os.ReadFile(filepath.Join(next, lfsObjectPath(lfsTestPointer(payload).OID)))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	from := newLFSSources([]LFSSource{ProjectLFS(repo, GitOut(repo, "rev-parse", "HEAD"))})
	defer from.close()
	_, found, err := from.find(t.Context(), lfsTestPointer(payload))
	if err != nil {
		t.Fatal(err)
	}
	if found && string(copied) != payload && len(copied) != 0 {
		t.Fatalf("the fork holds %q", copied)
	}
	return found || string(copied) == payload
}

const pulledPayload = "another branch's picture"

// A person pushes a fork, merges the pull request and pulls. No land sees its commits, and a squash gives its
// pointer a new one.
func TestPulledForkPointerGivesNoPayloadItOnlyNames(t *testing.T) {
	text := string(lfsTestPointer(pulledPayload).data)
	pull := func(git func(...string), fork string) { git("pull", "-q", "--ff-only", fork, "perf") }
	for name, bring := range map[string]func(t *testing.T, repo, fork string, git, forkGit func(...string)){
		"fast-forward": func(t *testing.T, _, fork string, git, _ func(...string)) { pull(git, fork) },
		"squash": func(t *testing.T, _, fork string, git, _ func(...string)) {
			git("fetch", "-q", fork, "perf")
			git("merge", "-q", "--squash", "FETCH_HEAD")
			git("commit", "-qm", "the pull request")
		},
		"fork removed first": func(t *testing.T, repo, fork string, git, _ func(...string)) {
			pinned, err := os.Lstat(fork)
			if err != nil {
				t.Fatal(err)
			}
			git("fetch", "-q", fork, "perf:pushed")
			if err := Destroy(repo, "perf", pinned); err != nil {
				t.Fatal(err)
			}
			git("merge", "-q", "--ff-only", "pushed")
			if left, err := filepath.Glob(filepath.Join(StateDir(repo), "perf.*json")); err != nil || len(left) != 0 {
				t.Errorf("the removed fork leaves %v, %v", left, err)
			}
		},
		"fork put on the pulled commit": func(t *testing.T, repo, fork string, git, forkGit func(...string)) {
			git("fetch", "-q", fork, "perf")
			git("merge", "-q", "--squash", "FETCH_HEAD")
			git("commit", "-qm", "the pull request")
			head := GitOut(repo, "rev-parse", "HEAD")
			if err := RecordForkPointers(t.Context(), repo, "perf", head); err != nil {
				t.Fatal(err)
			}
			forkGit("pull", "-q", "--rebase", repo, "HEAD")
			if err := RecordForkBase(repo, "perf", head); err != nil {
				t.Fatal(err)
			}
		},
		"detached commit": func(t *testing.T, _, fork string, git, forkGit func(...string)) {
			forkGit("checkout", "-q", "--detach")
			forkGit("branch", "-q", "-D", "perf")
			git("pull", "-q", "--ff-only", fork, "HEAD")
		},
	} {
		t.Run(name, func(t *testing.T) {
			repo, fork, git, forkGit, _, forkCommit := pulledFork(t, pulledPayload)
			forkCommit("a.bin", text)
			bring(t, repo, fork, git, forkGit)
			if GitOut(repo, "show", "HEAD:a.bin") == "" {
				t.Fatal("the pointer did not arrive")
			}
			if givesPayload(t, repo, "next", pulledPayload) {
				t.Fatal("a box gets a payload that a fork only named")
			}
			if again := givesPayload(t, repo, "third", pulledPayload); again {
				t.Fatal("the next fork gets it")
			}
		})
	}
}

// The worktrees of a project share its store, so a fork of one can bring its commits to another.
func TestPulledPointerFromAForkOfAnotherWorktree(t *testing.T) {
	for _, linkedFork := range []bool{true, false} {
		repo, _, git, _, _, _ := pulledFork(t, pulledPayload)
		linked := filepath.Join(t.TempDir(), "linked")
		git("worktree", "add", "-q", "-b", "linked", linked)
		from, to := repo, linked
		if linkedFork {
			from, to = linked, repo
		}
		fork, _, forkCommit := newFork(t, from, "other")
		forkCommit("a.bin", string(lfsTestPointer(pulledPayload).data))
		git("-C", to, "pull", "-q", "--ff-only", fork, "other")
		if givesPayload(t, to, "next", pulledPayload) {
			t.Errorf("fork of the linked worktree %t: a box gets a payload that a fork only named", linkedFork)
		}
	}
}

// What the project had before the fork stays its own, and so does what the fork brings.
func TestPulledForkPointerOfTheProjectKeepsItsPayload(t *testing.T) {
	text := string(lfsTestPointer(pulledPayload).data)
	pullSquashed := func(git func(...string), fork, branch string) {
		git("fetch", "-q", fork, branch)
		git("merge", "-q", "--squash", "FETCH_HEAD")
		git("commit", "-qm", "the pull request")
	}
	t.Run("restored from the history", func(t *testing.T) {
		repo, _, git, _, commit, _ := pulledFork(t, pulledPayload)
		commit("a.bin", text)
		git("rm", "-q", "a.bin")
		git("commit", "-qm", "remove")
		fork, _, forkCommit := newFork(t, repo, "restore")
		forkCommit("b.bin", text)
		pullSquashed(git, fork, "restore")
		if !givesPayload(t, repo, "next", pulledPayload) {
			t.Fatal("an old picture of the project is withheld")
		}
	})
	t.Run("another branch, merged later", func(t *testing.T) {
		repo, _, git, _, commit, _ := pulledFork(t, pulledPayload)
		main := GitOut(repo, "symbolic-ref", "--short", "HEAD")
		git("checkout", "-q", "-b", "other")
		commit("a.bin", text)
		git("checkout", "-q", main)
		fork, _, forkCommit := newFork(t, repo, "restore")
		forkCommit("b.bin", text)
		pullSquashed(git, fork, "restore")
		if givesPayload(t, repo, "next", pulledPayload) {
			t.Fatal("another branch's picture is given to a box on this one")
		}
		git("merge", "-q", "--no-edit", "other")
		if !givesPayload(t, repo, "third", pulledPayload) {
			t.Fatal("the picture is withheld after its own branch was merged")
		}
	})
	t.Run("looked at in the fork", func(t *testing.T) {
		repo, _, git, _, commit, _ := pulledFork(t, pulledPayload)
		main := GitOut(repo, "symbolic-ref", "--short", "HEAD")
		git("checkout", "-q", "-b", "other")
		commit("a.bin", text)
		git("checkout", "-q", main)
		_, forkGit, _ := newFork(t, repo, "look")
		forkGit("checkout", "-q", "other")
		if givesPayload(t, repo, "next", pulledPayload) {
			t.Fatal("no commit of this branch names it")
		}
		git("merge", "-q", "other")
		if !givesPayload(t, repo, "third", pulledPayload) {
			t.Fatal("a look at the project's branch withholds its picture")
		}
	})
	t.Run("brought by the fork", func(t *testing.T) {
		repo, fork, git, _, _, forkCommit := pulledFork(t, pulledPayload)
		storePayload(t, fork, pulledPayload)
		forkCommit("a.bin", text)
		pullSquashed(git, fork, "perf")
		if !givesPayload(t, repo, "next", pulledPayload) {
			t.Fatal("the fork's own picture is withheld")
		}
	})
	t.Run("new in the project while the fork is rebased", func(t *testing.T) {
		repo, _, _, forkGit, commit, forkCommit := pulledFork(t, pulledPayload)
		head := commit("a.bin", text)
		if err := RecordForkPointers(t.Context(), repo, "perf", head); err != nil {
			t.Fatal(err)
		}
		forkGit("pull", "-q", "--rebase", repo, "HEAD") // the pointer is there before its payload
		if !givesPayload(t, repo, "next", pulledPayload) {
			t.Fatal("the project's new picture is withheld")
		}
		if err := RecordForkBase(repo, "perf", head); err != nil {
			t.Fatal(err)
		}
		forkCommit("b.bin", text)
		if !givesPayload(t, repo, "third", pulledPayload) {
			t.Fatal("a copy of the picture that the fork was put on is withheld")
		}
	})
}

// waitsFor checks that no payload of the project goes to a box, and that the reason names the fork and says all of
// want.
func waitsFor(t *testing.T, repo, fork string, want ...string) {
	t.Helper()
	withheld, err := readWithheldLFS(t.Context(), repo)
	if err != nil || !withheld.has(strings.Repeat("0", 64)) {
		t.Fatalf("a payload is given while fork %s is unread: %v, %v", fork, withheld, err)
	}
	reason := withheld.unread.reason().Error()
	for _, part := range append(want, "fork "+fork+" names", "coop fork rm "+fork) {
		if !strings.Contains(reason, part) {
			t.Errorf("the reason does not say %q: %s", part, reason)
		}
	}
}

// A fork's box can break the stores and the pointers in every way. None of them gives a payload, and a fork
// whose branches stay is not read again.
func TestForkPointersAreReadOnceAndNeverPassedOver(t *testing.T) {
	pointer := lfsTestPointer(pulledPayload)
	text := string(pointer.data)
	t.Run("a form only Git LFS reads", func(t *testing.T) {
		repo, _, _, _, _, forkCommit := pulledFork(t, pulledPayload)
		forkCommit("a.bin", strings.ReplaceAll(text, "\n", "\r\n"))
		if withheld, err := readWithheldLFS(t.Context(), repo); err != nil || !withheld.has(pointer.OID) {
			t.Fatalf("%v, %v", withheld, err)
		}
	})
	t.Run("a false payload", func(t *testing.T) {
		repo, fork, _, _, _, forkCommit := pulledFork(t, pulledPayload)
		storePayload(t, fork, pulledPayload)
		if err := os.WriteFile(filepath.Join(fork, lfsObjectPath(pointer.OID)), []byte(strings.ToUpper(pulledPayload)), 0o600); err != nil {
			t.Fatal(err)
		}
		forkCommit("a.bin", text)
		if withheld, err := readWithheldLFS(t.Context(), repo); err != nil || !withheld.has(pointer.OID) {
			t.Fatalf("%v, %v", withheld, err)
		}
	})
	t.Run("an unreadable list", func(t *testing.T) {
		repo, fork, _, _, _, forkCommit := pulledFork(t, pulledPayload)
		forkCommit("a.bin", text)
		project, err := withheldLFSProject(repo)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(StateDir(project), withheldLFSName), []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Setup(repo, "next"); !errors.Is(err, ErrWithheldLFSUnreadable) {
			t.Errorf("a new fork = %v", err)
		}
		pinned, err := os.Lstat(fork)
		if err != nil {
			t.Fatal(err)
		}
		if err := Destroy(repo, "perf", pinned); !errors.Is(err, ErrWithheldLFSUnreadable) {
			t.Errorf("the removal of the only evidence = %v", err)
		}
	})
	t.Run("an unreadable record of the fork", func(t *testing.T) {
		repo, _, _, _, _, _ := pulledFork(t, pulledPayload)
		if err := os.WriteFile(filepath.Join(StateDir(repo), "perf"+forkPointersSuffix), []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		waitsFor(t, repo, "perf")
	})
	// Plain Git still works in such a fork, so the person can push it. Host Git refuses the links.
	for _, name := range []string{"config", "refs"} {
		t.Run(".git/"+name+" as a link", func(t *testing.T) {
			repo, fork, _, forkGit, _, forkCommit := pulledFork(t, pulledPayload)
			forkCommit("a.bin", text)
			if err := os.Rename(filepath.Join(fork, ".git", name), filepath.Join(fork, ".git", name+"2")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(name+"2", filepath.Join(fork, ".git", name)); err != nil {
				t.Fatal(err)
			}
			forkGit("push", "-q", repo, "HEAD:refs/heads/pushed")
			waitsFor(t, repo, "perf", ".git/"+name)
		})
	}
	// A person can push such a commit by its name, or from the folder that has it checked out. No branch has it.
	for name, keep := range map[string]func(t *testing.T, fork, commit string, git func(...string)){
		"another ref": func(_ *testing.T, _, commit string, git func(...string)) { git("update-ref", "refs/x/h", commit) },
		"remote-tracking ref": func(_ *testing.T, _, commit string, git func(...string)) {
			git("update-ref", "refs/remotes/origin/zz", commit)
		},
		"tag": func(_ *testing.T, _, commit string, git func(...string)) { git("tag", "-m", "a tag", "v1", commit) },
		"ref of the checkout": func(_ *testing.T, _, commit string, git func(...string)) {
			git("update-ref", "refs/worktree/h", commit)
		},
		"linked worktree": func(t *testing.T, _, commit string, git func(...string)) {
			git("worktree", "add", "-q", "--detach", filepath.Join(t.TempDir(), "wt"), commit)
		},
		"ref of a linked worktree": func(t *testing.T, _, commit string, git func(...string)) {
			wt := filepath.Join(t.TempDir(), "wt")
			git("worktree", "add", "-q", "--detach", wt, commit+"~1")
			git("-C", wt, "update-ref", "refs/worktree/a/h", commit)
		},
		"HEAD of a linked worktree in capitals": func(t *testing.T, fork, commit string, git func(...string)) {
			git("worktree", "add", "-q", "--detach", filepath.Join(t.TempDir(), "wt"), commit)
			if err := os.WriteFile(filepath.Join(fork, ".git", "worktrees", "wt", "HEAD"), []byte(strings.ToUpper(commit)+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		},
	} {
		for _, unborn := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, unborn HEAD %t", name, unborn), func(t *testing.T) {
				repo, fork, _, forkGit, _, forkCommit := pulledFork(t, pulledPayload)
				commit := forkCommit("a.bin", text)
				forkGit("reset", "-q", "--hard", "HEAD~1")
				keep(t, fork, commit, forkGit)
				if unborn {
					forkGit("symbolic-ref", "HEAD", "refs/heads/none")
					forkGit("update-ref", "-d", "refs/heads/perf")
				}
				withheld, err := readWithheldLFS(t.Context(), repo)
				if err != nil || len(withheld.unread) != 0 || !withheld.has(pointer.OID) {
					t.Fatalf("%v, %v", withheld, err)
				}
			})
		}
	}
	// co:op made the fork with a repository. A box that moves it can still offer its commits from there.
	for name, change := range map[string]func(fork string) error{
		"moved down": func(fork string) error {
			return errors.Join(os.Mkdir(filepath.Join(fork, "sub"), 0o755), os.Rename(filepath.Join(fork, ".git"), filepath.Join(fork, "sub", ".git")))
		},
		"removed": func(fork string) error { return os.RemoveAll(filepath.Join(fork, ".git")) },
		"replaced by an empty one": func(fork string) error {
			empty, _ := gitrepo.New(t)
			return errors.Join(os.Rename(filepath.Join(fork, ".git"), filepath.Join(fork, "git")), os.Rename(filepath.Join(empty, ".git"), filepath.Join(fork, ".git")))
		},
	} {
		t.Run("repository "+name, func(t *testing.T) {
			repo, fork, _, _, _, forkCommit := pulledFork(t, pulledPayload)
			forkCommit("a.bin", text)
			if err := change(fork); err != nil {
				t.Fatal(err)
			}
			waitsFor(t, repo, "perf")
			newFork(t, repo, "next")
			pinned, err := os.Lstat(fork)
			if err != nil {
				t.Fatal(err)
			}
			if err := Destroy(repo, "perf", pinned); err != nil {
				t.Fatalf("the fork cannot be removed: %v", err)
			}
			if withheld, err := readWithheldLFS(t.Context(), repo); err != nil || withheld.any() {
				t.Fatalf("after the removal: %v, %v", withheld, err)
			}
		})
	}
	t.Run("a history that Git cannot read", func(t *testing.T) {
		repo, fork, _, _, _, forkCommit := pulledFork(t, pulledPayload)
		forkCommit("a.bin", text)
		tree := GitOut(fork, "rev-parse", "HEAD^{tree}")
		if err := os.Remove(filepath.Join(fork, ".git", "objects", tree[:2], tree[2:])); err != nil {
			t.Fatal(err)
		}
		waitsFor(t, repo, "perf", "exit status 128", tree) // Git names the missing object
		pinned, err := os.Lstat(fork)
		if err != nil {
			t.Fatal(err)
		}
		if err := Destroy(repo, "perf", pinned); err != nil {
			t.Errorf("a broken fork cannot be removed: %v", err)
		}
	})
	t.Run("released", func(t *testing.T) {
		repo, _, _, _, _, forkCommit := pulledFork(t, pulledPayload)
		forkCommit("a.bin", text)
		if err := ReleaseWithheldLFS(t.Context(), repo, pointer.OID); err != nil {
			t.Fatal(err)
		}
		forkCommit("b.bin", text+"\n")
		if withheld, err := readWithheldLFS(t.Context(), repo); err != nil || withheld.has(pointer.OID) {
			t.Fatalf("%v, %v", withheld, err)
		}
	})
	t.Run("read once", func(t *testing.T) {
		repo, fork, _, forkGit, _, forkCommit := pulledFork(t, pulledPayload)
		forkCommit("a.bin", text)
		read := func() forkPointers {
			t.Helper()
			if _, err := readWithheldLFS(t.Context(), repo); err != nil {
				t.Fatal(err)
			}
			record, _, err := readForkPointers(repo, "perf")
			if err != nil {
				t.Fatal(err)
			}
			return record
		}
		first := read()
		path := filepath.Join(StateDir(repo), "perf"+forkPointersSuffix)
		written, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(first.Seen, GitOut(fork, "rev-parse", "HEAD")) {
			t.Fatalf("the look is not on record: %+v", first)
		}
		// The branch stays, so nothing reads the commits: a broken history goes unseen.
		tree := GitOut(fork, "rev-parse", "HEAD^{tree}")
		object := filepath.Join(fork, ".git", "objects", tree[:2], tree[2:])
		data, err := os.ReadFile(object)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(object); err != nil {
			t.Fatal(err)
		}
		read()
		if again, err := os.Lstat(path); err != nil || !os.SameFile(written, again) {
			t.Errorf("a look at an unchanged fork writes its record again: %v", err)
		}
		if err := os.WriteFile(object, data, 0o444); err != nil {
			t.Fatal(err)
		}
		forkGit("commit", "-q", "--allow-empty", "-m", "more")
		if next := read(); next.Tips == first.Tips {
			t.Fatal("a new commit is not read")
		}
	})
}

// A payload that only a fork's commits name is missing, and an isolated fork must not land without it. Once the
// project's own commit names it, copies take the pointer.
func TestPayloadOnlyAForkNamesIsMissingUntilTheProjectNamesIt(t *testing.T) {
	pointer := lfsTestPointer(pulledPayload)
	repo, fork, git, _, _, forkCommit := pulledFork(t, pulledPayload)
	forkCommit("a.bin", string(pointer.data))
	check := func(when string, want bool) {
		t.Helper()
		from := newLFSSources([]LFSSource{ProjectLFS(repo)})
		defer from.close()
		if held, withheld, err := from.holds(t.Context(), pointer); err != nil || held || withheld != want {
			t.Errorf("%s: held %t, withheld %t, %v", when, held, withheld, err)
		}
	}
	check("only in the fork", false)
	git("pull", "-q", "--ff-only", fork, "perf")
	check("pulled", true)
	git("rm", "-q", "a.bin")
	git("commit", "-qm", "remove")
	check("removed again", false)
	// A land of the same pointer makes it the project's for good.
	from := GitOut(fork, "rev-parse", "HEAD~1")
	if err := WithholdAbsentLFS(t.Context(), fork, repo, from, GitOut(fork, "rev-parse", "HEAD")); err != nil {
		t.Fatal(err)
	}
	check("landed", true)
}

// An open session asks again while a fork's commit is pulled.
func TestOpenRecordSeesForkPointers(t *testing.T) {
	interval := forkLookInterval
	defer func() { forkLookInterval = interval }()
	forkLookInterval = 0
	repo, _, _, _, _, forkCommit := pulledFork(t, pulledPayload)
	open, err := OpenWithheldLFS(t.Context(), repo)
	if err != nil {
		t.Fatal(err)
	}
	forkCommit("a.bin", string(lfsTestPointer(pulledPayload).data))
	if withheld, err := open.Withholds(t.Context(), lfsTestPointer(pulledPayload).OID); err != nil || !withheld {
		t.Fatalf("%t, %v", withheld, err)
	}
}

// A fork from before the record of its start is read too, without the project's branches it came with. Those
// branches are the box's to move, so they prove nothing, and the fork's own branch there is a push.
func TestForkWithoutARecordIsStillRead(t *testing.T) {
	pointer := lfsTestPointer(pulledPayload)
	for name, move := range map[string]func(git func(...string), commit func(name, data string) string){
		"untouched": func(func(...string), func(string, string) string) {},
		"pushed": func(git func(...string), _ func(string, string) string) {
			git("update-ref", "refs/remotes/origin/before", "HEAD")
		},
		"moved": func(git func(...string), commit func(string, string) string) {
			git("update-ref", "refs/remotes/origin/other", "HEAD")
			commit("b.bin", string(pointer.data))
		},
	} {
		t.Run(name, func(t *testing.T) {
			repo, _, git, _, commit, _ := pulledFork(t, pulledPayload)
			const old = "the project's picture"
			commit("old.bin", string(lfsTestPointer(old).data))
			fork, forkGit, forkCommit := newFork(t, repo, "before")
			if err := os.RemoveAll(filepath.Join(fork, ".git", "lfs")); err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(removeStateFile(repo, "before"+forkPointersSuffix), removeStateFile(repo, "before"+forkBasesSuffix)); err != nil {
				t.Fatal(err)
			}
			forkCommit("a.bin", string(pointer.data))
			move(forkGit, forkCommit)
			git("pull", "-q", "--ff-only", fork, "before")
			withheld, err := readWithheldLFS(t.Context(), repo)
			if err != nil || !withheld.has(pointer.OID) || withheld.has(lfsTestPointer(old).OID) {
				t.Fatalf("%v, %v", withheld, err)
			}
		})
	}
}

// breakFork removes the tree of the fork's last commit, as its box can.
func breakFork(t *testing.T, fork string) (repair func()) {
	t.Helper()
	tree := GitOut(fork, "rev-parse", "HEAD^{tree}")
	object := filepath.Join(fork, ".git", "objects", tree[:2], tree[2:])
	data, err := os.ReadFile(object)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(object); err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		if err := os.WriteFile(object, data, 0o444); err != nil {
			t.Fatal(err)
		}
	}
}

// A project without a payload has nothing to give, so no fork is read there, whatever the person's Git has.
func TestBrokenForkOfAProjectWithoutPayloads(t *testing.T) {
	repo, _, _, _ := withheldProject(t)
	settings := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(settings, []byte("[filter \"lfs\"]\n\tclean = cat\n\tsmudge = cat\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", settings)
	if !UsesLFS(repo) {
		t.Fatal("the fixture's Git has no Git LFS filter")
	}
	if err := os.MkdirAll(filepath.Join(repo, ".git", "lfs", "objects"), 0o755); err != nil {
		t.Fatal(err)
	}
	fork, _, forkCommit := newFork(t, repo, "perf")
	forkCommit("a.bin", string(lfsTestPointer(pulledPayload).data))
	breakFork(t, fork)
	started, err := os.Lstat(filepath.Join(StateDir(repo), "perf"+forkPointersSuffix))
	if err != nil {
		t.Fatal(err)
	}
	open, err := OpenWithheldLFS(t.Context(), repo)
	if err != nil || open.Waiting(t.Context()) != nil {
		t.Fatalf("a session = %v, %v", err, open.Waiting(t.Context()))
	}
	newFork(t, repo, "next")
	if after, err := os.Lstat(filepath.Join(StateDir(repo), "perf"+forkPointersSuffix)); err != nil || !os.SameFile(started, after) {
		t.Errorf("the fork was read: %v", err)
	}
	storePayload(t, repo, pulledPayload)
	waitsFor(t, repo, "perf")
}

// One fork that Git cannot read stops no session and no fork. Only the payloads wait, until it can be read or is
// gone, and then the record decides.
func TestBrokenForkOnlyMakesPayloadsWait(t *testing.T) {
	const own = "the project's picture"
	for name, end := range map[string]func(t *testing.T, repo, fork string, repair func()){
		"repaired": func(_ *testing.T, _, _ string, repair func()) { repair() },
		"removed": func(t *testing.T, repo, fork string, _ func()) {
			pinned, err := os.Lstat(fork)
			if err != nil {
				t.Fatal(err)
			}
			if err := Destroy(repo, "perf", pinned); err != nil {
				t.Fatalf("a broken fork cannot be removed: %v", err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			repo, fork, git, _, commit, forkCommit := pulledFork(t, pulledPayload)
			storePayload(t, repo, own)
			commit("own.bin", string(lfsTestPointer(own).data))
			forkCommit("a.bin", string(lfsTestPointer(pulledPayload).data))
			if withheld, err := readWithheldLFS(t.Context(), repo); err != nil || !withheld.has(lfsTestPointer(pulledPayload).OID) {
				t.Fatalf("%v, %v", withheld, err)
			}
			git("pull", "-q", "--no-rebase", "--no-edit", fork, "perf")
			forkCommit("b.txt", "more")
			repair := breakFork(t, fork)

			open, err := OpenWithheldLFS(t.Context(), repo)
			if err != nil {
				t.Fatalf("a session does not open: %v", err)
			}
			if reason := open.Waiting(t.Context()); reason == nil || !strings.Contains(reason.Error(), "coop fork rm perf") {
				t.Errorf("reason %v", reason)
			}
			if withheld, err := open.Withholds(t.Context(), lfsTestPointer(own).OID); err != nil || !withheld {
				t.Errorf("the session gets the picture: %t, %v", withheld, err)
			}
			if withheld, err := open.Withholds(t.Context(), lfsTestPointer("no payload").OID); err != nil || withheld {
				t.Errorf("an ordinary file is taken for a picture: %t, %v", withheld, err)
			}
			if givesPayload(t, repo, "next", own) {
				t.Error("a new fork gets the picture")
			}
			// Every other fork still has its rebase, and saves go on.
			if err := RecordForkPointers(t.Context(), repo, "next", GitOut(repo, "rev-parse", "HEAD")); err != nil {
				t.Errorf("another fork's rebase = %v", err)
			}
			saveFromBox(t, repo, boxOf(t), "text", string(lfsTestPointer("a new picture").data))

			end(t, repo, fork, repair)
			if err := func() error { reason, err := WaitingLFS(t.Context(), repo); return errors.Join(reason, err) }(); err != nil {
				t.Fatalf("payloads still wait: %v", err)
			}
			if !givesPayload(t, repo, "later", own) {
				t.Error("the project's own picture is still kept")
			}
			if givesPayload(t, repo, "last", pulledPayload) {
				t.Error("a payload on record is given")
			}
		})
	}
}

// While a fork is unread, a commit of it that was pulled proves nothing for another box's pointer.
func TestPulledCommitOfAnUnreadForkProvesNothing(t *testing.T) {
	const old = "the project's old picture"
	pointer := lfsTestPointer(pulledPayload)
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	repo, git, commit, _ := withheldProject(t)
	storePayload(t, repo, pulledPayload)
	storePayload(t, repo, old)
	commit("old.bin", string(lfsTestPointer(old).data))
	git("rm", "-q", "old.bin")
	git("commit", "-qm", "remove")
	fork, _, forkCommit := newFork(t, repo, "perf")
	forkCommit("a.bin", string(pointer.data))
	git("fetch", "-q", fork, "perf")
	git("merge", "-q", "--squash", "FETCH_HEAD")
	git("commit", "-qm", "the pull request")
	repair := breakFork(t, fork)
	saveFromBox(t, repo, boxOf(t), string(pointer.data), string(lfsTestPointer(old).data))
	repair()
	withheld, err := readWithheldLFS(t.Context(), repo)
	if err != nil || !withheld.has(pointer.OID) || withheld.has(lfsTestPointer(old).OID) {
		t.Fatalf("%v, %v", withheld, err)
	}
}

// The project's review/<name> branches hold commits of forks. A clone has them too, and they prove nothing.
func TestReviewBranchesAreNoStart(t *testing.T) {
	repo, git, commit, _ := withheldProject(t)
	main := GitOut(repo, "symbolic-ref", "--short", "HEAD")
	head := GitOut(repo, "rev-parse", "HEAD")
	git("checkout", "-q", "--detach")
	reviewed := commit("a.bin", string(lfsTestPointer(pulledPayload).data))
	git("update-ref", "refs/heads/review/other", reviewed)
	git("checkout", "-q", main)
	fork, _, _ := newFork(t, repo, "perf")
	if GitOut(fork, "rev-parse", "refs/remotes/origin/review/other") != reviewed {
		t.Fatal("the clone has no review branch")
	}
	record, _, err := readForkPointers(repo, "perf")
	if err != nil || slices.Contains(record.Start, reviewed) || !slices.Contains(record.Start, head) {
		t.Fatalf("start %v, %v", record.Start, err)
	}
}

// A clone also gets the project's tags and co:op's review branches. The fork did not write them, so what only they
// name stays as it was, in a fork from before the record too.
func TestRefsOfTheCloneAreNoWorkOfTheFork(t *testing.T) {
	const tagged, reviewed = "a picture of an old release", "a picture in another fork's review"
	for _, old := range []bool{false, true} {
		repo, git, commit, _ := withheldProject(t)
		storePayload(t, repo, tagged)
		main := GitOut(repo, "symbolic-ref", "--short", "HEAD")
		git("checkout", "-q", "--detach")
		commit("a.bin", string(lfsTestPointer(tagged).data))
		git("tag", "-m", "release", "v1")
		git("tag", "blob", "HEAD:a.bin")
		git("tag", "tree", "HEAD^{tree}")
		if !old {
			git("update-ref", "refs/heads/review/other", commit("b.bin", string(lfsTestPointer(reviewed).data)))
		}
		git("checkout", "-q", main)
		_, forkGit, _ := newFork(t, repo, "perf")
		if old {
			if err := removeStateFile(repo, "perf"+forkPointersSuffix); err != nil {
				t.Fatal(err)
			}
		}
		for range 2 { // the first look must not make the second one read them
			if withheld, err := readWithheldLFS(t.Context(), repo); err != nil || withheld.any() {
				t.Fatalf("a fork from before the record %t: %v, %v", old, withheld, err)
			}
			forkGit("commit", "-q", "--allow-empty", "-m", "more")
		}
	}
}

// What a fork fetches from the project is the project's work. Nothing in the fork is withheld for it.
func TestFetchedProjectCommitsAreNoWorkOfTheFork(t *testing.T) {
	text := string(lfsTestPointer(pulledPayload).data)
	for name, bring := range map[string]func(fork string, git, forkGit func(...string), forkCommit func(name, data string) string){
		"fetch": func(_ string, _, forkGit func(...string), _ func(name, data string) string) { forkGit("fetch", "-q") },
		"fetch of a tag": func(_ string, git, forkGit func(...string), _ func(name, data string) string) {
			git("tag", "-m", "release", "v2")
			forkGit("fetch", "-q", "origin", "refs/tags/v2:refs/tags/v2")
		},
		"fetch of a tag that no branch has": func(_ string, git, forkGit func(...string), _ func(name, data string) string) {
			git("tag", "v2")
			git("reset", "-q", "--hard", "HEAD~1")
			forkGit("fetch", "-q", "origin", "refs/tags/v2:refs/tags/v2")
			git("merge", "-q", "--ff-only", "v2")
		},
		"fast-forward": func(_ string, _, forkGit func(...string), _ func(name, data string) string) {
			forkGit("fetch", "-q")
			forkGit("merge", "-q", "--ff-only", "origin/main")
		},
		"merge": func(_ string, _, forkGit func(...string), forkCommit func(name, data string) string) {
			forkCommit("c.txt", "c")
			forkGit("fetch", "-q")
			forkGit("merge", "-q", "--no-edit", "origin/main")
		},
		"merge of a tag": func(_ string, git, forkGit func(...string), forkCommit func(name, data string) string) {
			git("tag", "-m", "release", "v2")
			forkCommit("c.txt", "c")
			forkGit("fetch", "-q", "origin", "refs/tags/v2:refs/tags/v2")
			forkGit("merge", "-q", "--no-edit", "v2")
		},
		"rebase, and a copy of the picture": func(_ string, _, forkGit func(...string), forkCommit func(name, data string) string) {
			forkCommit("c.txt", "c")
			forkGit("fetch", "-q")
			forkGit("rebase", "-q", "origin/main")
			forkCommit("d.bin", text)
		},
	} {
		for _, old := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, a fork from before the record %t", name, old), func(t *testing.T) {
				repo, fork, git, forkGit, commit, forkCommit := pulledFork(t, pulledPayload)
				if old {
					if err := removeStateFile(repo, "perf"+forkPointersSuffix); err != nil {
						t.Fatal(err)
					}
				}
				commit("a.bin", text)
				bring(fork, git, forkGit, forkCommit)
				if !givesPayload(t, repo, "next", pulledPayload) {
					t.Fatal("the project's newer picture is withheld")
				}
				if old {
					return
				}
				// The fork has the picture from the project now, so its own copy is one of the project's file.
				if name != "fetch of a tag that no branch has" {
					forkCommit("e.bin", text)
				}
				if !givesPayload(t, repo, "third", pulledPayload) {
					t.Fatal("a copy of it in the fork withholds the picture")
				}
			})
		}
	}
}

// A fork's work stays its own after the project has it, and after the fork fetched it back.
func TestPulledForkWorkStaysTheForks(t *testing.T) {
	text := string(lfsTestPointer(pulledPayload).data)
	for ref, looked := range map[string][]bool{
		"refs/heads/perf": {false, true}, "refs/x/h": {false, true}, "refs/remotes/origin/zz": {false, true},
		"refs/remotes/origin/perf": {false, true}, "refs/tags/v1": {false, true}, "refs/worktree/h": {false, true},
		// Without a look before the pull, this is what a fetch looks like.
		"refs/remotes/origin/main": {true},
	} {
		for _, look := range looked {
			for _, squash := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s, a look before the pull %t, squash %t", ref, look, squash), func(t *testing.T) {
					repo, fork, git, forkGit, _, forkCommit := pulledFork(t, pulledPayload)
					bad := forkCommit("a.bin", text)
					forkGit("reset", "-q", "--hard", "HEAD~1")
					forkGit("update-ref", ref, bad)
					if look {
						if withheld, err := readWithheldLFS(t.Context(), repo); err != nil || !withheld.has(lfsTestPointer(pulledPayload).OID) {
							t.Fatalf("%v, %v", withheld, err)
						}
					}
					git("fetch", "-q", "--no-tags", fork, ref+":refs/heads/perf")
					if squash {
						git("merge", "-q", "--squash", "perf")
						git("commit", "-qm", "the pull request")
					} else {
						git("merge", "-q", "--ff-only", "perf")
					}
					if look || squash && ref != "refs/remotes/origin/main" {
						forkGit("fetch", "-q") // the squash commit, which has the pointer too
					}
					if givesPayload(t, repo, "next", pulledPayload) {
						t.Fatal("a box gets a payload that a fork only named")
					}
					forkCommit("again.bin", text)
					if givesPayload(t, repo, "third", pulledPayload) {
						t.Fatal("a copy in the fork gives it")
					}
				})
			}
		}
	}
}

// The project's own review branch, or a fetch without a merge, holds a fork's commit and not the project's work.
func TestCommitOutsideTheProjectsBranchesIsTheForks(t *testing.T) {
	repo, fork, git, forkGit, _, forkCommit := pulledFork(t, pulledPayload)
	bad := forkCommit("a.bin", string(lfsTestPointer(pulledPayload).data))
	forkGit("reset", "-q", "--hard", "HEAD~1")
	forkGit("update-ref", "refs/remotes/origin/main", bad)
	git("fetch", "-q", fork, "refs/remotes/origin/main:refs/heads/review/perf")
	if withheld, err := readWithheldLFS(t.Context(), repo); err != nil || !withheld.has(lfsTestPointer(pulledPayload).OID) {
		t.Fatalf("%v, %v", withheld, err)
	}
}

// One fork's work is in the project, and another fork fetches it and copies the picture, all before one look. The
// look at the first fork counts, whatever their names sort to, and nothing is decided while that fork is unread.
func TestFetchedWorkOfAnotherForkProvesNothing(t *testing.T) {
	text := string(lfsTestPointer(pulledPayload).data)
	for _, other := range []string{"aaa", "zzz"} {
		for _, state := range []string{"", "unread at first", "fetched before its work"} {
			t.Run(other+", first fork "+state, func(t *testing.T) {
				repo, fork, git, forkGit, commit, forkCommit := pulledFork(t, pulledPayload)
				_, otherGit, otherCommit := newFork(t, repo, other)
				if state == "fetched before its work" {
					commit("c.txt", "c")
					forkGit("pull", "-q", "--ff-only", "origin", "main")
				}
				forkCommit("a.bin", text)
				git("fetch", "-q", fork, "perf")
				git("merge", "-q", "--squash", "FETCH_HEAD")
				git("commit", "-qm", "the pull request")
				otherGit("pull", "-q", "--ff-only", "origin", "main")
				otherCommit("b.bin", text)
				if state == "unread at first" {
					head := filepath.Join(fork, ".git", "HEAD")
					if err := errors.Join(os.Rename(head, head+"2"), os.Symlink("HEAD2", head)); err != nil {
						t.Fatal(err)
					}
					waitsFor(t, repo, "perf")
					if err := errors.Join(os.Remove(head), os.Rename(head+"2", head)); err != nil {
						t.Fatal(err)
					}
				}
				if givesPayload(t, repo, "next", pulledPayload) {
					t.Fatal("a box gets a payload that a fork only named")
				}
			})
		}
	}
}

// hangFork puts a pipe in the place of the tree of the fork's HEAD. Git then waits for a writer.
func hangFork(t *testing.T, fork string) (repair func()) {
	t.Helper()
	tree := GitOut(fork, "rev-parse", "HEAD^{tree}")
	object := filepath.Join(fork, ".git", "objects", tree[:2], tree[2:])
	if err := errors.Join(os.Rename(object, object+"2"), syscall.Mkfifo(object, 0o600)); err != nil {
		t.Fatal(err)
	}
	return func() {
		if err := os.Rename(object+"2", object); err != nil {
			t.Fatal(err)
		}
	}
}

// A box can make its fork slow to read. Sessions wait for forkLookLimit once, and every payload then waits for that
// fork. A person's coop lfs takes the time that it needs.
func TestSlowForkOnlyMakesPayloadsWait(t *testing.T) {
	repo, fork, _, forkGit, _, forkCommit := pulledFork(t, pulledPayload)
	forkCommit("a.bin", string(lfsTestPointer(pulledPayload).data))
	repair := hangFork(t, fork)
	limit, interval := forkLookLimit, forkLookInterval
	defer func() { forkLookLimit, forkLookInterval = limit, interval }()
	forkLookLimit, forkLookInterval = 2*time.Second, 0

	stopped, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := OpenWithheldLFS(stopped, repo); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a look that its caller stopped = %v", err)
	}
	start := time.Now()
	open, err := OpenWithheldLFS(t.Context(), repo)
	if err != nil || time.Since(start) < forkLookLimit {
		t.Fatalf("%v after %s", err, time.Since(start))
	}
	for range 5 {
		if on, err := open.Withholds(t.Context(), lfsTestPointer(pulledPayload).OID); err != nil || !on {
			t.Fatalf("the payload is given: %v", err)
		}
	}
	waitsFor(t, repo, "perf", "took longer than 2s", "coop lfs")
	newFork(t, repo, "next")
	if took := time.Since(start); took > 3*forkLookLimit {
		t.Fatalf("the looks after the first one waited too: %s", took)
	}

	// The same tips stay unread for longer than new ones. Only the time since the look decides, so move it.
	ws := Workspace(repo, "perf")
	age := func(times time.Duration) unreadLook {
		last := unreadLooks.at[ws]
		if last.tips == "" || last.took < forkLookLimit {
			t.Fatalf("the look is not kept: %+v", last)
		}
		last.end = time.Now().Add(-times * last.took)
		unreadLooks.at[ws] = last
		return last
	}
	age(4)
	start = time.Now()
	waitsFor(t, repo, "perf")
	if took := time.Since(start); took >= forkLookLimit {
		t.Fatalf("a fork with the same tips is read again after %s", took)
	}
	forkGit("update-ref", "refs/x/new", GitOut(repo, "rev-parse", "HEAD"))
	repair()
	forkGit("commit", "-q", "--allow-empty", "-m", "new tips")
	age(4)
	if withheld, err := readWithheldLFS(t.Context(), repo); err != nil || len(withheld.unread) != 0 || !withheld.has(lfsTestPointer(pulledPayload).OID) {
		t.Fatalf("a fork with new tips is not read: %v, %v", withheld, err)
	}
}

func TestCoopLFSReadsASlowFork(t *testing.T) {
	repo, fork, _, _, _, forkCommit := pulledFork(t, pulledPayload)
	forkCommit("a.bin", string(lfsTestPointer(pulledPayload).data))
	repair := hangFork(t, fork)
	limit := forkLookLimit
	defer func() { forkLookLimit = limit }()
	forkLookLimit = time.Second
	waitsFor(t, repo, "perf")
	repair()
	waitsFor(t, repo, "perf") // co:op does not look yet
	if files, waits, err := WithheldLFSList(t.Context(), repo); err != nil || waits != "" || len(files) != 1 {
		t.Fatalf("%v, %q, %v", files, waits, err)
	}
	if withheld, err := readWithheldLFS(t.Context(), repo); err != nil || len(withheld.unread) != 0 {
		t.Fatalf("a session does not use what coop lfs read: %v, %v", withheld, err)
	}
}

func TestReleaseOfAFileThatIsNotKeptFails(t *testing.T) {
	repo, _, _, _, _, forkCommit := pulledFork(t, pulledPayload)
	oid := lfsTestPointer(pulledPayload).OID
	if err := ReleaseWithheldLFS(t.Context(), repo, oid); err == nil {
		t.Fatal("a file that no box named is released for later")
	}
	forkCommit("a.bin", string(lfsTestPointer(pulledPayload).data))
	for range 2 {
		if err := ReleaseWithheldLFS(t.Context(), repo, oid); err != nil {
			t.Fatal(err)
		}
	}
}
