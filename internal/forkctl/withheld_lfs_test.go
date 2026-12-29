package forkctl

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/testutil/lfsrepo"
)

// The project may have no Git LFS store when a fork's pointer lands: the payload the pointer names can
// arrive later, with git lfs fetch --all or another branch.
func TestLandedPointerIsOnRecordBeforeItsPayloadArrives(t *testing.T) {
	repo := initRepo(t)
	writeTaskFile(t, filepath.Join(repo, ".gitattributes"), lfsrepo.Attributes)
	git(t, repo, "add", ".gitattributes")
	git(t, repo, "commit", "-qm", "attributes")
	ws, err := forkspace.Setup(repo, "art")
	if err != nil {
		t.Fatal(err)
	}
	pointer, object := lfsrepo.Pointer(lfsrepo.Secret)
	writeTaskFile(t, filepath.Join(ws, "leak.bin"), pointer)
	git(t, ws, "add", "leak.bin")
	git(t, ws, "commit", "-qm", "leak")
	installLFSFilter(t, repo)
	if landed, err := mergeOneForTest(t, &Control{cfg: &config.Config{}}, repo, "", "art", false); err != nil || !landed {
		t.Fatalf("merge = %v, %v", landed, err)
	}
	if pathExists(filepath.Join(repo, ".git", "lfs", "objects")) {
		t.Fatal("the fixture's project has a Git LFS store")
	}
	writeTaskFile(t, filepath.Join(repo, object), lfsrepo.Secret)
	// The person's git lfs checkout fills the project's own file. A new fork is made from the commit.
	writeTaskFile(t, filepath.Join(repo, "leak.bin"), lfsrepo.Secret)

	later, err := forkspace.Setup(repo, "later")
	if err != nil {
		t.Fatal(err)
	}
	dir, head := t.TempDir(), forkspace.GitOut(later, "rev-parse", "HEAD")
	from := forkspace.ForkLFS{Fork: later, Project: repo, Onto: forkspace.GitOut(repo, "rev-parse", "HEAD")}
	if pointers, err := forkspace.CopyReviewCheckout(t.Context(), later, dir, head, "later", from); err != nil || strings.Join(pointers, " ") != "leak.bin" {
		t.Fatalf("copy leaves %q, %v", pointers, err)
	}
	for _, copied := range []string{later, dir} {
		wantLFSFiles(t, copied, map[string]string{"leak.bin": pointer})
		if pathExists(filepath.Join(copied, object)) {
			t.Errorf("%s holds the payload", copied)
		}
	}
}

// Git LFS also reads pointers that co:op does not, and fills the file. co:op cannot tell which payload such
// a file names, so it refuses to land one, also from a commit whose file a later one replaced.
func TestMergeRefusesPointersInFormsCoopDoesNotRead(t *testing.T) {
	repo, ws := lfsFork(t, "--global")
	pointer := stolenPointer(t, repo, ws)
	git(t, ws, "reset", "-q", "--soft", "HEAD~1")
	head, base := forkspace.GitOut(repo, "rev-parse", "HEAD"), forkspace.GitOut(ws, "rev-parse", "HEAD")
	for name, form := range map[string]string{
		"no final newline":    strings.TrimSuffix(pointer, "\n"),
		"extra blank line":    pointer + "\n",
		"CRLF":                strings.ReplaceAll(pointer, "\n", "\r\n"),
		"hawser version":      strings.Replace(pointer, "git-lfs.github.com", "hawser.github.com", 1),
		"leading blank line":  "\n" + pointer,
		"space after size":    strings.TrimSuffix(pointer, "\n") + " \n",
		"extension first":     "ext-0-foo sha256:" + strings.Repeat("0", 64) + "\n" + pointer,
		"in an older version": strings.TrimSuffix(pointer, "\n"),
	} {
		t.Run(name, func(t *testing.T) {
			git(t, ws, "update-ref", "refs/heads/art", base)
			writeTaskFile(t, filepath.Join(ws, "leak.bin"), form)
			// As a box can: git add would take some of these forms as a payload.
			blob := nativeGitOut(t, ws, "hash-object", "-w", "--no-filters", "leak.bin")
			git(t, ws, "update-index", "--add", "--cacheinfo", "100644,"+blob+",leak.bin")
			git(t, ws, "commit", "-qm", "leak")
			if name == "in an older version" {
				writeTaskFile(t, filepath.Join(ws, "leak.bin"), "replaced\n")
				git(t, ws, "add", "leak.bin")
				git(t, ws, "commit", "-qm", "replaced")
			}
			landed, err := mergeOneForTest(t, &Control{cfg: &config.Config{}}, repo, "", "art", false)
			if landed || err == nil || !strings.Contains(err.Error(), "nothing landed") || !strings.Contains(err.Error(), `"leak.bin"`) {
				t.Errorf("merge = %v, %v", landed, err)
			}
			if got := forkspace.GitOut(repo, "rev-parse", "HEAD"); got != head {
				t.Fatalf("the project moved to %s", got)
			}
		})
	}
}

// Git LFS writes an empty file for a pointer with size 0, whatever hash it names. The hash still goes on
// record, since another commit can name it with its real size.
func TestLandedPointerWithSizeZeroGivesNoPayload(t *testing.T) {
	repo, ws := lfsFork(t, "--global")
	real := stolenPointer(t, repo, ws)
	git(t, ws, "reset", "-q", "--soft", "HEAD~1")
	zero := real[:strings.LastIndex(real, "size ")] + "size 0\n"
	writeTaskFile(t, filepath.Join(ws, "leak.bin"), zero)
	git(t, ws, "add", "leak.bin")
	git(t, ws, "commit", "-qm", "leak")
	c := &Control{cfg: &config.Config{}}
	// While the project has the payload, such a pointer does not land at all: Git LFS would delete it.
	if landed, err := mergeOneForTest(t, c, repo, "", "art", false); err == nil || landed || !strings.Contains(err.Error(), "size does not match") {
		t.Fatalf("merge into a project that has the payload = %v, %v", landed, err)
	}
	_, object := lfsPointer("not the fork's to read")
	away := filepath.Join(t.TempDir(), "payload")
	if err := os.Rename(filepath.Join(repo, object), away); err != nil {
		t.Fatal(err)
	}
	if landed, err := mergeOneForTest(t, c, repo, "", "art", false); err != nil || !landed {
		t.Fatalf("merge = %v, %v", landed, err)
	}
	if err := os.Rename(away, filepath.Join(repo, object)); err != nil {
		t.Fatal(err)
	}
	// The next land names the hash with its size, and its project already has a commit that names it.
	writeTaskFile(t, filepath.Join(ws, "leak.bin"), real)
	git(t, ws, "add", "leak.bin")
	git(t, ws, "commit", "-qm", "real size")
	if landed, err := mergeOneForTest(t, c, repo, "", "art", false); err != nil || !landed {
		t.Fatalf("second merge = %v, %v", landed, err)
	}
	later, err := forkspace.Setup(repo, "later")
	if err != nil {
		t.Fatal(err)
	}
	wantLFSFiles(t, later, map[string]string{"leak.bin": real, "project.bin": "the project's new picture"})
	wantLFSFiles(t, repo, map[string]string{"leak.bin": real})
}

// Git LFS itself copies the payloads into a clone of a local project. The stand-in filter of the other
// tests cannot, so only the real one shows what a new fork gets.
func TestNewForkGetsNoWithheldPayloadFromGitLFS(t *testing.T) {
	program, err := exec.LookPath("git-lfs")
	if err != nil {
		t.Skip("git-lfs is not on PATH: what the real Git LFS copies into a new fork is not checked")
	}
	for _, storage := range []string{"default", "shared"} {
		t.Run(storage, func(t *testing.T) {
			repo, ws := lfsFork(t, "--global")
			for name, args := range map[string]string{"clean": "clean -- %f", "smudge": "smudge -- %f", "process": "filter-process"} {
				git(t, repo, "config", "--global", "filter.lfs."+name, "'"+program+"' "+args)
			}
			pointer := stolenPointer(t, repo, ws)
			if storage == "shared" {
				moved := filepath.Join(t.TempDir(), "lfs")
				if err := os.CopyFS(moved, os.DirFS(filepath.Join(repo, ".git", "lfs"))); err != nil {
					t.Fatal(err)
				}
				git(t, repo, "config", "--global", "lfs.storage", moved)
			}
			if landed, err := mergeOneForTest(t, &Control{cfg: &config.Config{}}, repo, "", "art", false); err != nil || !landed {
				t.Fatalf("merge = %v, %v", landed, err)
			}
			later, err := forkspace.Setup(repo, "later")
			if err != nil {
				t.Fatal(err)
			}
			wantLFSFiles(t, later, map[string]string{"leak.bin": pointer, "project.bin": "the project's new picture"})
			if _, object := lfsPointer("not the fork's to read"); pathExists(filepath.Join(later, object)) {
				t.Error("the new fork's store holds the payload")
			}
			// Without the record Git LFS does give it, so the check above is about the record.
			if err := os.Remove(filepath.Join(forkspace.StateDir(repo), ".lfs-withheld.json")); err != nil {
				t.Fatal(err)
			}
			control, err := forkspace.Setup(repo, "control")
			if err != nil {
				t.Fatal(err)
			}
			wantLFSFiles(t, control, map[string]string{"leak.bin": "not the fork's to read"})
		})
	}
}

// An isolated fork starts, is reviewed and lands while the project's commit names a withheld payload, and
// none of its copies holds that payload.
func TestIsolatedForkGetsNoWithheldPayload(t *testing.T) {
	repo := initRepo(t)
	lfsrepo.CommitWithheld(t, repo)
	repo, ws, _, c := isolatedTestForkFromRepo(t, repo)
	lfsrepo.CheckWithheld(t, ws, true)
	writeTaskFile(t, filepath.Join(ws, "feature.txt"), "feature\n")
	git(t, ws, "add", "feature.txt")
	git(t, ws, "commit", "-qm", "feature")
	result, err := c.mergeOne(repo, gatePlan{}, "isolated", false)
	defer result.approval.close()
	if err != nil || !result.landed {
		t.Fatalf("merge: %+v, %v", result, err)
	}
	pointer, _ := lfsrepo.Pointer(lfsrepo.Secret)
	wantLFSFiles(t, repo, map[string]string{"kept.bin": lfsrepo.Kept, "leak.bin": pointer, "feature.txt": "feature\n"})
}

// An isolated fork that commits a pointer gets no payload of the project for it in the copy that co:op
// checks. One that only an older version names goes on record when the fork lands.
func TestIsolatedForkGetsNoPayloadItOnlyNames(t *testing.T) {
	repo := initRepo(t)
	writeTaskFile(t, filepath.Join(repo, ".gitattributes"), lfsrepo.Attributes)
	git(t, repo, "add", ".gitattributes")
	git(t, repo, "commit", "-qm", "attributes")
	repo, ws, identity, c := isolatedTestForkFromRepo(t, repo)
	pointer, object := lfsrepo.Pointer(lfsrepo.Secret)
	writeTaskFile(t, filepath.Join(repo, object), lfsrepo.Secret)
	writeTaskFile(t, filepath.Join(ws, "leak.bin"), pointer)
	git(t, ws, "add", "leak.bin")
	git(t, ws, "commit", "-qm", "leak")
	if candidate, err := prepareIsolatedCandidate(repo, "isolated", identity, false); err == nil || !strings.Contains(err.Error(), "missing verified LFS object") {
		candidate.cleanup()
		t.Fatalf("candidate: %v", err)
	}
	writeTaskFile(t, filepath.Join(ws, "leak.bin"), "replaced\n")
	git(t, ws, "add", "leak.bin")
	git(t, ws, "commit", "-qm", "replaced")
	result, err := c.mergeOne(repo, gatePlan{}, "isolated", false)
	defer result.approval.close()
	if err != nil || !result.landed {
		t.Fatalf("merge: %+v, %v", result, err)
	}
	// The project goes back to the version that names it.
	writeTaskFile(t, filepath.Join(repo, "leak.bin"), pointer)
	git(t, repo, "add", "leak.bin")
	git(t, repo, "commit", "-qm", "back")
	later, err := forkspace.SetupIsolatedContext(t.Context(), repo, "later", forkspace.GitOut(repo, "rev-parse", "HEAD"))
	if err != nil {
		t.Fatal(err)
	}
	wantLFSFiles(t, later, map[string]string{"leak.bin": pointer})
}

// A resolved rebase goes from its private copy into the fork, also when the project's commit under it
// names a withheld payload.
func TestInstalledRebaseGetsNoWithheldPayload(t *testing.T) {
	repo, ws, identity, c := reviewedForkForGate(t, "resolved")
	looks := filepath.Join(forkspace.StateDir(repo), identity.Name+".pointers.json")
	before, err := os.ReadFile(looks)
	if err != nil {
		t.Fatal(err)
	}
	// The project had another picture for a while, which the fork's copy of this history does not hold.
	old, oldObject := lfsrepo.Pointer("an older picture")
	writeTaskFile(t, filepath.Join(repo, oldObject), "an older picture")
	writeTaskFile(t, filepath.Join(repo, "old.bin"), old)
	git(t, repo, "add", "old.bin")
	git(t, repo, "commit", "-qm", "old")
	git(t, repo, "rm", "-q", "old.bin")
	git(t, repo, "commit", "-qm", "remove")
	lfsrepo.CommitWithheld(t, repo)
	request := mergeConflictRecorded(t, c, repo, identity)
	candidate, current, err := tasks.ReadForkCandidate(repo, identity)
	if err != nil || !current {
		t.Fatalf("candidate: %v", err)
	}
	// The refused merge looked at the fork already. The installation must not need it.
	if err := os.WriteFile(looks, before, 0o600); err != nil {
		t.Fatal(err)
	}
	private := filepath.Join(t.TempDir(), "private")
	git(t, ws, "clone", "-q", "--no-local", ws, private)
	git(t, private, "fetch", "-q", repo, request.Onto)
	git(t, private, "checkout", "-q", "-B", identity.Name, request.Onto)
	writeTaskFile(t, filepath.Join(private, "feature.txt"), "resolved\n")
	git(t, private, "add", "feature.txt")
	git(t, private, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "resolved")
	_, kept := lfsrepo.Pointer(lfsrepo.Kept)
	writeTaskFile(t, filepath.Join(private, kept), lfsrepo.Kept)
	controller, err := forkspace.BeginExecution(repo, forkspace.ExecutionSpec{
		Kind: forkspace.ExecutionForkLoop, Role: forkspace.ExecutionRoleController, Workspace: ws, Fork: &identity, SourceID: "loop-test",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := forkspace.EndExecution(repo, controller); err != nil {
			t.Error(err)
		}
	}()
	head := forkspace.GitOut(private, "rev-parse", "HEAD")
	if err := c.InstallRebase(t.Context(), repo, controller, candidate, request, candidate.Head, private, head); err != nil {
		t.Fatal(err)
	}
	lfsrepo.CheckWithheld(t, ws, true)
	_, leak := lfsrepo.Pointer(lfsrepo.Secret)
	if listed, _, err := forkspace.WithheldLFSList(t.Context(), repo); err != nil || len(listed) != 1 || listed[0].SHA256 != filepath.Base(leak) {
		t.Fatalf("the project's own pictures count as the fork's: %+v, %v", listed, err)
	}
}

// The person merged the fork's pull request as a squash and pulled. A rebase then drops the fork's own commit,
// and nothing else says that its box named the payload.
func TestRebaseOntoAPulledForkKeepsItsPointersOnRecord(t *testing.T) {
	for _, merge := range []bool{false, true} {
		repo := initRepo(t)
		writeTaskFile(t, filepath.Join(repo, ".gitattributes"), lfsrepo.Attributes)
		git(t, repo, "add", ".gitattributes")
		git(t, repo, "commit", "-qm", "attributes")
		ws, err := forkspace.Setup(repo, "art")
		if err != nil {
			t.Fatal(err)
		}
		pointer, object := lfsrepo.Pointer(lfsrepo.Secret)
		writeTaskFile(t, filepath.Join(repo, object), lfsrepo.Secret)
		writeTaskFile(t, filepath.Join(ws, "leak.bin"), pointer)
		git(t, ws, "add", "leak.bin")
		git(t, ws, "commit", "-qm", "leak")
		git(t, repo, "fetch", "-q", ws, "art")
		git(t, repo, "merge", "-q", "--squash", "FETCH_HEAD")
		git(t, repo, "commit", "-qm", "the pull request")
		if merge {
			writeTaskFile(t, filepath.Join(ws, "more.txt"), "more\n")
			git(t, ws, "add", "more.txt")
			git(t, ws, "commit", "-qm", "more")
			if landed, err := mergeOneForTest(t, &Control{cfg: &config.Config{}}, repo, "", "art", false); err != nil || !landed {
				t.Fatalf("merge = %v, %v", landed, err)
			}
		} else {
			onto := forkspace.GitOut(repo, "rev-parse", "HEAD")
			git(t, ws, "fetch", "-q", repo, onto)
			if conflicts, err := RebaseOnHost(repo, ws, "art", onto, "coop fork art --loop"); err != nil || len(conflicts) != 0 {
				t.Fatalf("rebase = %v, %v", conflicts, err)
			}
			SetForkBase(repo, ws, onto)
		}
		later, err := forkspace.Setup(repo, "later")
		if err != nil {
			t.Fatal(err)
		}
		wantLFSFiles(t, later, map[string]string{"leak.bin": pointer})
		if pathExists(filepath.Join(later, object)) {
			t.Errorf("merge %t: a new fork holds the payload", merge)
		}
	}
}

// A box can make its own fork unreadable for co:op. The project's other forks are still made, rebased and landed,
// their files only wait as pointers, and coop fork rm removes the broken one.
func TestBrokenForkStopsNoOtherFork(t *testing.T) {
	for name, damage := range map[string]func(git string) error{
		"config is a link": func(git string) error {
			return errors.Join(os.Rename(filepath.Join(git, "config"), filepath.Join(git, "config2")), os.Symlink("config2", filepath.Join(git, "config")))
		},
		"no HEAD": func(git string) error { return os.Remove(filepath.Join(git, "HEAD")) },
	} {
		t.Run(name, func(t *testing.T) {
			repo := initRepo(t)
			lfsrepo.CommitWithheld(t, repo)
			installLFSFilter(t, repo)
			broken, err := forkspace.Setup(repo, "broken")
			if err != nil {
				t.Fatal(err)
			}
			if err := damage(filepath.Join(broken, ".git")); err != nil {
				t.Fatal(err)
			}
			ws, err := forkspace.Setup(repo, "art")
			if err != nil {
				t.Fatalf("a new fork = %v", err)
			}
			kept, _ := lfsrepo.Pointer(lfsrepo.Kept)
			wantLFSFiles(t, ws, map[string]string{"kept.bin": kept})
			writeTaskFile(t, filepath.Join(ws, "more.txt"), "more\n")
			writeTaskFile(t, filepath.Join(ws, "new.bin"), "the fork's picture")
			git(t, ws, "add", "more.txt", "new.bin")
			git(t, ws, "commit", "-qm", "more")
			git(t, repo, "commit", "-q", "--allow-empty", "-m", "the project goes on")
			if landed, err := mergeOneForTest(t, &Control{cfg: &config.Config{}}, repo, "", "art", false); err != nil || !landed {
				t.Fatalf("merge = %v, %v", landed, err)
			}
			wantLFSFiles(t, repo, map[string]string{"new.bin": "the fork's picture"}) // the project's own file waits for nothing
			if code, err := (&Control{cfg: &config.Config{RepoOverride: repo}}).ForkRm([]string{"broken", "--force", "--yes"}); code != 0 || err != nil || pathExists(broken) {
				t.Fatalf("coop fork rm = %d, %v", code, err)
			}
			later, err := forkspace.Setup(repo, "later")
			if err != nil {
				t.Fatal(err)
			}
			lfsrepo.CheckWithheld(t, later, true)
		})
	}
}

// A land can come while co:op clones the project for a new fork. The clone's Git LFS then filled the file,
// so co:op makes the fork again. The stand-in filter lands the record in the middle of the clone.
func TestNewForkSeesALandDuringItsClone(t *testing.T) {
	repo := initRepo(t)
	lfsrepo.CommitWithheld(t, repo)
	record := filepath.Join(forkspace.StateDir(repo), ".lfs-withheld.json")
	early := filepath.Join(t.TempDir(), "record")
	if err := os.Rename(record, early); err != nil {
		t.Fatal(err)
	}
	filter := filepath.Join(t.TempDir(), "smudge")
	if err := os.WriteFile(filter, []byte("#!/bin/sh\nif [ -n \"$GIT_LFS_SKIP_SMUDGE\" ]; then exec cat; fi\ncat >/dev/null\ncp '"+early+"' '"+record+"'\nprintf %s \""+lfsrepo.Secret+"\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "config", "--global", "filter.lfs.smudge", "'"+filter+"'")
	git(t, repo, "config", "--global", "filter.lfs.clean", "cat")
	ws, err := forkspace.Setup(repo, "during")
	if err != nil {
		t.Fatal(err)
	}
	if !pathExists(record) {
		t.Fatal("the clone ran no filter, so nothing landed during it")
	}
	lfsrepo.CheckWithheld(t, ws, true)
}

// A merge killed over a file that was already a withheld pointer does not ask for its contents, and the
// command it prints fills only the files that co:op emptied.
func TestInterruptedMergeLeavesWithheldPointers(t *testing.T) {
	repo, _ := lfsFork(t, "--local")
	commitLFS(t, repo, "sub/shared.bin", "a file of the same name")
	commitLFS(t, repo, "x[1].bin", "a name that is a pattern")
	commitLFS(t, repo, "x1.bin", "what that pattern matches")
	lfsrepo.CommitWithheld(t, repo)
	from := forkspace.GitOut(repo, "rev-parse", "HEAD")
	pointers := map[string]string{}
	for name, payload := range map[string]string{
		"leak.bin": lfsrepo.Secret, "shared.bin": "shared, first version", "sub/shared.bin": "a file of the same name",
		"x[1].bin": "a name that is a pattern", "x1.bin": "what that pattern matches",
	} {
		pointers[name], _ = lfsPointer(payload)
	}
	// The fork changes each file of the refusal, and leak.bin.
	git(t, repo, "checkout", "-q", "-b", "next")
	for _, name := range []string{"leak.bin", "shared.bin", "x[1].bin"} {
		commitLFS(t, repo, name, "next "+name)
	}
	to := forkspace.GitOut(repo, "rev-parse", "HEAD")
	git(t, repo, "-c", "filter.lfs.smudge=cat", "reset", "-q", "--hard", from)
	git(t, repo, "-c", "filter.lfs.smudge=cat", "checkout", "-q", "main")
	for name, pointer := range pointers {
		writeTaskFile(t, filepath.Join(repo, name), pointer)
	}
	if err := forkspace.WriteMergeCheckout(repo, "art", forkspace.MergeCheckout{From: from, To: to}); err != nil {
		t.Fatal(err)
	}
	refusal := interruptedCheckoutRefusal(repo)
	if refusal == nil {
		t.Fatal("no refusal")
	}
	if text := refusal.Error(); strings.Contains(text, "leak.bin") || !strings.Contains(text, `git lfs checkout /shared.bin '/x\[1\].bin'`) {
		t.Fatalf("the refusal says:\n%s", text)
	}
	program, err := exec.LookPath("git-lfs")
	if err != nil {
		t.Skip("git-lfs is not on PATH: what the printed command fills is not checked")
	}
	for name, args := range map[string]string{"clean": "clean -- %f", "smudge": "smudge -- %f", "process": "filter-process"} {
		git(t, repo, "config", "--local", "filter.lfs."+name, "'"+program+"' "+args)
	}
	cmd := exec.Command("sh", "-c", `git lfs checkout /shared.bin '/x\[1\].bin'`)
	cmd.Dir = repo
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	pointers["shared.bin"], pointers["x[1].bin"] = "shared, first version", "a name that is a pattern"
	wantLFSFiles(t, repo, pointers)
	if refusal := interruptedCheckoutRefusal(repo); refusal != nil {
		t.Fatalf("still refused:\n%s", refusal.Error())
	}
}

// Git LFS deletes the project's payload at a checkout of a pointer to it with a wrong size. A fork that commits
// one is not merged and gets no review branch in the project, also when a later commit replaces the file.
func TestForkPointerWithAWrongSizeNeverReachesTheProject(t *testing.T) {
	kept, object := lfsrepo.Pointer(lfsrepo.Kept)
	wrong := kept[:strings.LastIndex(kept, "size ")] + "size 99\n"
	refused := func(t *testing.T, repo, head string, err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), `"wrong.bin"`) || !strings.Contains(err.Error(), "size does not match") {
			t.Errorf("err = %v", err)
		}
		if got := forkspace.GitOut(repo, "rev-parse", "HEAD"); got != head {
			t.Errorf("the project moved to %s", got)
		}
		wantLFSFiles(t, repo, map[string]string{object: lfsrepo.Kept})
	}
	commit := func(t *testing.T, ws string) {
		t.Helper()
		writeTaskFile(t, filepath.Join(ws, "wrong.bin"), wrong)
		git(t, ws, "add", "wrong.bin")
		git(t, ws, "commit", "-qm", "wrong")
		writeTaskFile(t, filepath.Join(ws, "wrong.bin"), "replaced\n")
		git(t, ws, "add", "wrong.bin")
		git(t, ws, "commit", "-qm", "replaced")
	}
	t.Run("shared", func(t *testing.T) {
		repo := initRepo(t)
		lfsrepo.CommitWithheld(t, repo)
		ws, err := forkspace.Setup(repo, "art")
		if err != nil {
			t.Fatal(err)
		}
		commit(t, ws)
		head := forkspace.GitOut(repo, "rev-parse", "HEAD")
		refused(t, repo, head, gitFetchInto(repo, ws, "art"))
		if tip := forkspace.GitOut(repo, "rev-parse", "--verify", "--quiet", "refs/heads/review/art"); tip != "" {
			t.Errorf("the project has the review branch at %s", tip)
		}
		landed, err := mergeOneForTest(t, &Control{cfg: &config.Config{}}, repo, "", "art", false)
		if landed {
			t.Error("the fork landed")
		}
		refused(t, repo, head, err)
		// The last step of a merge asks again.
		git(t, repo, "fetch", "-q", ws, "art")
		sparse, err := forkspace.ReadSparseCheckout(t.Context(), repo)
		if err != nil {
			t.Fatal(err)
		}
		refused(t, repo, head, fastForward(repo, ws, "art", head, forkspace.GitOut(ws, "rev-parse", "HEAD"), sparse))
	})
	t.Run("isolated", func(t *testing.T) {
		repo := initRepo(t)
		lfsrepo.CommitWithheld(t, repo)
		repo, ws, _, c := isolatedTestForkFromRepo(t, repo)
		commit(t, ws)
		head := forkspace.GitOut(repo, "rev-parse", "HEAD")
		result, err := c.mergeOne(repo, gatePlan{}, "isolated", false)
		defer result.approval.close()
		if result.landed {
			t.Error("the fork landed")
		}
		refused(t, repo, head, err)
	})
}
