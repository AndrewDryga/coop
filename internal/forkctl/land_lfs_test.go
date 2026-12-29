package forkctl

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/tasks"
)

// lfsPointer is the pointer Git LFS commits for payload, and where its store keeps the payload.
func lfsPointer(payload string) (pointer, object string) {
	oid := fmt.Sprintf("%x", sha256.Sum256([]byte(payload)))
	return fmt.Sprintf("version https://git-lfs.github.com/spec/v1\noid sha256:%s\nsize %d\n", oid, len(payload)),
		filepath.Join(".git", "lfs", "objects", oid[:2], oid[2:4], oid)
}

// installLFSFilter configures a stand-in for `git lfs install` in the global config: a required
// filter whose clean keeps a copy in the store of the git dir it runs under, as Git LFS does, and
// whose smudge fails like Git LFS with no store or server to read, unless told to skip.
func installLFSFilter(t *testing.T, repo string) {
	t.Helper()
	installLFSFilterIn(t, repo, "--global")
}

func installLFSFilterIn(t *testing.T, repo, scope string) {
	t.Helper()
	dir := t.TempDir()
	clean := `#!/bin/sh
f=$(mktemp); trap 'rm -f "$f"' EXIT; cat >"$f"
if head -c 256 "$f" | grep -q '^version '; then cat "$f"; exit; fi
sum=$( (sha256sum "$f" 2>/dev/null || shasum -a 256 "$f") | cut -d' ' -f1)
store=$(git rev-parse --git-dir)/lfs/objects/$(echo "$sum" | cut -c1-2)/$(echo "$sum" | cut -c3-4)
mkdir -p "$store"; cp "$f" "$store/$sum"
printf 'version https://git-lfs.github.com/spec/v1\noid sha256:%s\nsize %d\n' "$sum" "$(wc -c <"$f")"
`
	smudge := "#!/bin/sh\n[ -n \"$GIT_LFS_SKIP_SMUDGE\" ] || { echo 'no such object' >&2; exit 2; }\nexec cat\n"
	for name, script := range map[string]string{"clean": clean, "smudge": smudge} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		git(t, repo, "config", scope, "filter.lfs."+name, "'"+path+"'")
	}
	git(t, repo, "config", scope, "filter.lfs.required", "true")
}

// nativeGitOut is what the person's own git prints in dir, without Coop's trusted view.
func nativeGitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func readLanded(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestMergeBringsTheForksLFSFiles(t *testing.T) {
	repo := initRepo(t)
	writeTaskFile(t, filepath.Join(repo, ".gitattributes"), "*.bin filter=lfs diff=lfs merge=lfs -text\n")
	own, _ := lfsPointer("the project's own picture")
	writeTaskFile(t, filepath.Join(repo, "own.bin"), own)
	git(t, repo, "add", ".gitattributes", "own.bin")
	git(t, repo, "commit", "-qm", "track")
	ws, err := forkspace.Setup(repo, "art")
	if err != nil {
		t.Fatal(err)
	}
	// The agent's box has Git LFS; the pointers and the store are what it leaves behind.
	versions := []string{"first version of the picture", strings.Repeat("second version ", 100)}
	for _, payload := range versions {
		pointer, object := lfsPointer(payload)
		writeTaskFile(t, filepath.Join(ws, object), payload)
		writeTaskFile(t, filepath.Join(ws, "art.bin"), pointer)
		git(t, ws, "add", "art.bin")
		git(t, ws, "commit", "-qm", "art")
	}
	lost, _ := lfsPointer("a payload the fork never had")
	writeTaskFile(t, filepath.Join(ws, "lost.bin"), lost)
	git(t, ws, "add", "lost.bin")
	git(t, ws, "commit", "-qm", "lost")
	installLFSFilter(t, repo)
	// A git status under the view reads the file through the filter, which stores it there.
	writeTaskFile(t, filepath.Join(repo, "own.bin"), "the project's own picture")
	git(t, repo, "add", "own.bin")
	hourAgo := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(repo, "own.bin"), hourAgo, hourAgo); err != nil {
		t.Fatal(err)
	}
	if gitTrackedDirty(repo) || len(viewLFSPayloads(t, repo)) == 0 {
		t.Fatal("the fixture's filter stored nothing in the view")
	}

	c := &Control{cfg: &config.Config{}}
	if landed, err := mergeOneForTest(t, c, repo, "", "art", false); err != nil || !landed {
		t.Fatalf("merge = %v, %v", landed, err)
	}
	if got := readLanded(t, filepath.Join(repo, "art.bin")); got != versions[1] {
		t.Fatalf("the merged file holds %.60q, not its payload", got)
	}
	if got := readLanded(t, filepath.Join(repo, "lost.bin")); got != lost {
		t.Fatalf("a file with no payload anywhere holds %.60q, not its pointer", got)
	}
	for _, payload := range versions {
		_, object := lfsPointer(payload)
		if got := readLanded(t, filepath.Join(repo, object)); got != payload {
			t.Fatalf("the parent's store holds %.60q for a merged version", got)
		}
	}
	if copies := viewLFSPayloads(t, repo); len(copies) != 0 {
		t.Fatalf("the merge left payload copies in co:op's own Git view: %v", copies)
	}
	if status := nativeGitOut(t, repo, "status", "--porcelain"); status != "" {
		t.Fatalf("the merge left the parent changed:\n%s", status)
	}
}

// viewLFSPayloads lists the payloads Git LFS stored in the trusted view of repo.
func viewLFSPayloads(t *testing.T, repo string) []string {
	t.Helper()
	views, err := filepath.Glob(filepath.Join(os.Getenv(forkspace.GitViewRootEnv), "*"))
	if err != nil {
		t.Fatal(err)
	}
	for _, view := range views {
		if store, err := os.Readlink(filepath.Join(view, "objects")); err == nil && store == filepath.Join(repo, ".git", "objects") {
			payloads, err := filepath.Glob(filepath.Join(view, "lfs", "objects", "*", "*", "*"))
			if err != nil {
				t.Fatal(err)
			}
			return payloads
		}
	}
	t.Fatalf("no Git view of %s", repo)
	return nil
}

// A project whose Git LFS keeps its files outside .git/lfs finds the merged ones there when the
// person's global config says so. The project's own config, which a box can write, chooses no folder
// for co:op to write to: the merge names it instead.
func TestMergePutsLFSPayloadsInTheTrustedStorage(t *testing.T) {
	for _, scope := range []string{"--global", "--local"} {
		t.Run(scope, func(t *testing.T) {
			repo := initRepo(t)
			ws, err := forkspace.Setup(repo, "art")
			if err != nil {
				t.Fatal(err)
			}
			pointer, object := lfsPointer("payload")
			writeTaskFile(t, filepath.Join(ws, object), "payload")
			writeTaskFile(t, filepath.Join(ws, ".gitattributes"), "*.bin filter=lfs -text\n")
			writeTaskFile(t, filepath.Join(ws, "art.bin"), pointer)
			git(t, ws, "add", ".gitattributes", "art.bin")
			git(t, ws, "commit", "-qm", "art")
			installLFSFilter(t, repo)
			storage := filepath.Join(t.TempDir(), "store")
			git(t, repo, "config", scope, "lfs.storage", storage)

			said := captureStderr(t, func() {
				if landed, err := mergeOneForTest(t, &Control{cfg: &config.Config{}}, repo, "", "art", true); err != nil || !landed {
					t.Fatalf("merge = %v, %v", landed, err)
				}
			})
			inDefault, inStorage := filepath.Join(repo, object), filepath.Join(storage, strings.TrimPrefix(object, filepath.Join(".git", "lfs")))
			want, none := inStorage, inDefault
			if scope == "--local" {
				want, none = inDefault, storage
			}
			if got := readLanded(t, want); got != "payload" {
				t.Errorf("%s holds %q", want, got)
			}
			if _, err := os.Lstat(none); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the merge also wrote %s: %v", none, err)
			}
			if got := readLanded(t, filepath.Join(repo, "art.bin")); got != "payload" {
				t.Errorf("the merged file holds %q, not its payload", got)
			}
			if warned := strings.Contains(said, storage); warned != (scope == "--local") {
				t.Errorf("the merge said:\n%s", said)
			}
		})
	}
}

// Without an lfs filter in a config Coop trusts the files stay pointers, but the payloads must not
// go with the fork.
func TestMergeKeepsLFSPayloadsWithoutAGlobalFilter(t *testing.T) {
	repo := initRepo(t)
	ws, err := forkspace.Setup(repo, "art")
	if err != nil {
		t.Fatal(err)
	}
	pointer, object := lfsPointer("payload")
	writeTaskFile(t, filepath.Join(ws, object), "payload")
	writeTaskFile(t, filepath.Join(ws, "art.bin"), pointer)
	git(t, ws, "add", "art.bin")
	git(t, ws, "commit", "-qm", "art")

	// A payload that is not what its pointer names stops the merge before it changes anything.
	writeTaskFile(t, filepath.Join(ws, object), "damaged")
	c := &Control{cfg: &config.Config{}}
	before := forkspace.GitOut(repo, "rev-parse", "HEAD")
	if landed, err := mergeOneForTest(t, c, repo, "", "art", false); landed || err == nil || !strings.Contains(err.Error(), "Git LFS files") {
		t.Fatalf("merge of a damaged payload = %v, %v", landed, err)
	}
	if after := forkspace.GitOut(repo, "rev-parse", "HEAD"); after != before {
		t.Fatalf("a refused merge moved the parent to %s", after)
	}
	if _, err := os.Lstat(filepath.Join(repo, object)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a damaged payload reached the parent: %v", err)
	}

	writeTaskFile(t, filepath.Join(ws, object), "payload")
	if landed, err := mergeOneForTest(t, c, repo, "", "art", false); err != nil || !landed {
		t.Fatalf("merge = %v, %v", landed, err)
	}
	if got := readLanded(t, filepath.Join(repo, object)); got != "payload" {
		t.Fatalf("the parent's store holds %q", got)
	}
}

func TestMergeReportsWhatGitSaidWhenTheParentCheckoutFails(t *testing.T) {
	repo := initRepo(t)
	ws, err := forkspace.Setup(repo, "broken")
	if err != nil {
		t.Fatal(err)
	}
	writeTaskFile(t, filepath.Join(ws, ".gitattributes"), "*.dat filter=sealed\n")
	writeTaskFile(t, filepath.Join(ws, "a.dat"), "data\n")
	git(t, ws, "add", "-A")
	git(t, ws, "commit", "-qm", "sealed")
	git(t, repo, "config", "--global", "filter.sealed.clean", "cat")
	git(t, repo, "config", "--global", "filter.sealed.smudge", "echo no key for it >&2; false")
	git(t, repo, "config", "--global", "filter.sealed.required", "true")

	landed, err := mergeOneForTest(t, &Control{cfg: &config.Config{}}, repo, "", "broken", true)
	if landed || err == nil || strings.Contains(err.Error(), "parent advanced") || !strings.Contains(err.Error(), "smudge filter sealed failed") {
		t.Fatalf("merge = %v, %v", landed, err)
	}
}

// The box can put anything at a payload's place in its store. A host open of a FIFO there waits for a
// writer that never comes.
func TestMergeRefusesAnLFSPayloadThatIsNoFile(t *testing.T) {
	repo := initRepo(t)
	ws, err := forkspace.Setup(repo, "art")
	if err != nil {
		t.Fatal(err)
	}
	pointer, object := lfsPointer("a picture")
	writeTaskFile(t, filepath.Join(ws, "art.bin"), pointer)
	git(t, ws, "add", "art.bin")
	git(t, ws, "commit", "-qm", "art")
	fifo := filepath.Join(ws, object)
	if err := os.MkdirAll(filepath.Dir(fifo), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
		t.Fatal(err)
	}
	head := forkspace.GitOut(repo, "rev-parse", "HEAD")
	type result struct {
		landed bool
		err    error
	}
	done := make(chan result, 1)
	go func() {
		landed, err := mergeOneForTest(t, &Control{cfg: &config.Config{}}, repo, "", "art", false)
		done <- result{landed, err}
	}()
	select {
	case got := <-done:
		if got.landed || got.err == nil || !strings.Contains(got.err.Error(), "not a regular file") || forkspace.GitOut(repo, "rev-parse", "HEAD") != head {
			t.Fatalf("merge = %v, %v", got.landed, got.err)
		}
	case <-time.After(30 * time.Second):
		// Free the blocked open, so the test ends instead of hanging too.
		if writer, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			_ = writer.Close()
		}
		<-done
		t.Fatal("the merge waits on a FIFO the fork put in its Git LFS store")
	}
}

// lfsFork is a project and its fork "art", which hold their Git LFS files as the box and the person's
// Git leave them: with the payloads in the files. Each changed one of them after the fork was made.
func lfsFork(t *testing.T, scope string) (repo, ws string) {
	t.Helper()
	repo = initRepo(t)
	writeTaskFile(t, filepath.Join(repo, ".gitattributes"), "*.bin filter=lfs diff=lfs merge=lfs -text\n")
	commitLFS(t, repo, "shared.bin", "shared, first version")
	commitLFS(t, repo, "same.bin", "never changed")
	ws, err := forkspace.Setup(repo, "art")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"shared.bin", "same.bin"} {
		hydrateLFS(t, repo, ws, name)
	}
	commitLFS(t, ws, "shared.bin", "shared, the fork's version")
	commitLFS(t, ws, "art.bin", "the fork's own picture")
	commitLFS(t, repo, "project.bin", "the project's new picture")
	installLFSFilterIn(t, repo, scope)
	return repo, ws
}

// commitLFS commits name as a pointer, with the payload in the store of dir and in the file.
func commitLFS(t *testing.T, dir, name, payload string) {
	t.Helper()
	pointer, object := lfsPointer(payload)
	writeTaskFile(t, filepath.Join(dir, object), payload)
	writeTaskFile(t, filepath.Join(dir, name), pointer)
	// Only the index: a commit that refreshes it would see the other hydrated files as changed.
	git(t, dir, "add", ".gitattributes", name)
	git(t, dir, "commit", "-qm", name)
	writeTaskFile(t, filepath.Join(dir, name), payload)
}

func hydrateLFS(t *testing.T, from, dir, name string) {
	t.Helper()
	payload := readLanded(t, filepath.Join(from, name))
	_, object := lfsPointer(payload)
	writeTaskFile(t, filepath.Join(dir, object), payload)
	writeTaskFile(t, filepath.Join(dir, name), payload)
}

func wantLFSFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, payload := range files {
		if got, _ := os.ReadFile(filepath.Join(dir, name)); string(got) != payload {
			t.Errorf("%s holds %.70q, want %q", filepath.Join(dir, name), got, payload)
		}
	}
}

// The fork's payloads are in its own store, where Git LFS does not look when co:op runs Git. With Git
// LFS set up only in the project's config, co:op's Git runs no filter and sees every payload as a change.
func TestMergeRebasesAForkWithLFSFiles(t *testing.T) {
	for _, scope := range []string{"--global", "--local"} {
		t.Run(scope, func(t *testing.T) {
			repo, ws := lfsFork(t, scope)
			if gitTrackedDirty(repo) || gitTrackedDirty(ws) || requireTrackedClean(ws, "art") != nil || ForkWorktreeClean(ws) != nil {
				t.Fatal("hydrated Git LFS files count as uncommitted changes")
			}
			landed, err := mergeOneForTest(t, &Control{cfg: &config.Config{}}, repo, "", "art", false)
			if err != nil || !landed {
				t.Fatalf("merge = %v, %v", landed, err)
			}
			files := map[string]string{
				"shared.bin": "shared, the fork's version", "art.bin": "the fork's own picture",
				"project.bin": "the project's new picture", "same.bin": "never changed",
			}
			wantLFSFiles(t, ws, files)
			wantLFSFiles(t, repo, files)
			if gitTrackedDirty(repo) || gitTrackedDirty(ws) {
				t.Error("the merge left changes")
			}
			// The files co:op wrote; the index of the others still has the pointer's size, from commitLFS.
			if status := nativeGitOut(t, repo, "status", "--porcelain", "--", "shared.bin", "art.bin"); status != "" {
				t.Errorf("the person's Git sees changes:\n%s", status)
			}
		})
	}
}

// An agent can leave another branch checked out, with other LFS files than the branch the merge lands.
func TestMergeSwitchesAForkWithLFSFilesToItsBranch(t *testing.T) {
	repo, ws := lfsFork(t, "--global")
	git(t, ws, "symbolic-ref", "HEAD", "refs/heads/stray")
	git(t, ws, "update-ref", "HEAD", "refs/heads/art")
	commitLFS(t, ws, "same.bin", "strayed")
	landed, err := mergeOneForTest(t, &Control{cfg: &config.Config{}}, repo, "", "art", false)
	if err != nil || !landed {
		t.Fatalf("merge = %v, %v", landed, err)
	}
	wantLFSFiles(t, ws, map[string]string{"same.bin": "never changed", "art.bin": "the fork's own picture"})
}

// A conflict aborts the rebase, and the fork's files come back with their payloads.
func TestMergeConflictKeepsTheForksLFSFiles(t *testing.T) {
	for _, scope := range []string{"--global", "--local"} {
		t.Run(scope, func(t *testing.T) {
			repo, ws := lfsFork(t, scope)
			conflictingWords(t, repo, ws)
			tip := forkspace.GitOut(ws, "rev-parse", "HEAD")
			landed, err := mergeOneForTest(t, &Control{cfg: &config.Config{}}, repo, "", "art", false)
			var failed *rebaseFailedError
			if landed || !errors.As(err, &failed) || strings.Join(failed.conflicts, " ") != "words.txt" {
				t.Fatalf("merge = %v, %v", landed, err)
			}
			if got := forkspace.GitOut(ws, "rev-parse", "refs/heads/art"); got != tip || gitTrackedDirty(ws) || leftoverRebaseState(ws) != "" {
				t.Fatalf("the refused merge left the fork at %s, was %s", got, tip)
			}
			wantLFSFiles(t, ws, map[string]string{
				"shared.bin": "shared, the fork's version", "art.bin": "the fork's own picture", "same.bin": "never changed",
			})
		})
	}
}

// A file that holds anything but its pointer's payload is an edit, and no merge writes over it.
func TestMergeRefusesAnEditedLFSFile(t *testing.T) {
	for _, scope := range []string{"--global", "--local"} {
		for _, side := range []string{"fork", "project"} {
			t.Run(scope+" "+side, func(t *testing.T) {
				repo, ws := lfsFork(t, scope)
				dir := map[string]string{"fork": ws, "project": repo}[side]
				writeTaskFile(t, filepath.Join(dir, "shared.bin"), "edited since")
				if !gitTrackedDirty(dir) {
					t.Fatal("an edited Git LFS file counts as unchanged")
				}
				landed, err := mergeOneForTest(t, &Control{cfg: &config.Config{}}, repo, "", "art", false)
				if landed || err == nil {
					t.Fatalf("merge = %v, %v", landed, err)
				}
				wantLFSFiles(t, dir, map[string]string{"shared.bin": "edited since"})
			})
		}
	}
}

// A gated review rebases a copy, which has none of the payloads, and its checks need them.
func TestGatedReviewRebasesAForkWithLFSFiles(t *testing.T) {
	repo, ws := lfsFork(t, "--global")
	candidate, err := prepareForkReviewCandidate(&config.Config{}, repo, ws, "art")
	if err != nil {
		t.Fatal(err)
	}
	defer candidate.cleanup()
	if candidate.conflict {
		t.Fatalf("the copy conflicts in %v", candidate.conflictFiles)
	}
	dir := t.TempDir()
	head := forkspace.GitOut(candidate.dir, "rev-parse", "refs/heads/art")
	from := forkspace.ForkLFS{Fork: ws, Project: repo, Onto: candidate.base}
	if pointers, err := forkspace.CopyReviewCheckout(t.Context(), candidate.dir, dir, head, "art", from); err != nil || len(pointers) != 0 {
		t.Fatalf("copy = %v, %v", pointers, err)
	}
	wantLFSFiles(t, dir, map[string]string{
		"shared.bin": "shared, the fork's version", "art.bin": "the fork's own picture",
		"project.bin": "the project's new picture", "same.bin": "never changed",
	})
}

// stolenPointer commits a pointer in the fork to a payload that only the project's store has, and that no
// commit of the project's branch names: another branch's file, or, in a storage all projects share, theirs.
func stolenPointer(t *testing.T, repo, ws string) string {
	t.Helper()
	pointer, object := lfsPointer("not the fork's to read")
	writeTaskFile(t, filepath.Join(repo, object), "not the fork's to read")
	writeTaskFile(t, filepath.Join(ws, "leak.bin"), pointer)
	git(t, ws, "add", "leak.bin")
	git(t, ws, "commit", "-qm", "leak")
	return pointer
}

// A fork gets no payload of the project by naming its hash: only those the project's own commits name.
func TestForkNamedPointersStayPointers(t *testing.T) {
	const told = "1 file is still a Git LFS pointer in "
	routes := map[string]func(t *testing.T, repo, ws string) (dir string){
		"merge": func(t *testing.T, repo, ws string) string {
			if landed, err := mergeOneForTest(t, &Control{cfg: &config.Config{}}, repo, "", "art", false); err != nil || !landed {
				t.Fatalf("merge = %v, %v", landed, err)
			}
			return ws
		},
		"conflict": func(t *testing.T, repo, ws string) string {
			conflictingWords(t, repo, ws)
			if landed, err := mergeOneForTest(t, &Control{cfg: &config.Config{}}, repo, "", "art", false); err == nil || landed {
				t.Fatalf("merge = %v, %v", landed, err)
			}
			return ws
		},
		"host rebase": func(t *testing.T, repo, ws string) string {
			onto := forkspace.GitOut(repo, "rev-parse", "HEAD")
			git(t, ws, "fetch", "-q", repo, onto)
			if conflicts, err := RebaseOnHost(repo, ws, "art", onto, "coop fork art --loop"); err != nil || len(conflicts) != 0 {
				t.Fatalf("rebase = %v, %v", conflicts, err)
			}
			return ws
		},
		"reset": func(t *testing.T, repo, ws string) string {
			onto, tip := forkspace.GitOut(repo, "rev-parse", "HEAD"), forkspace.GitOut(ws, "rev-parse", "HEAD")
			git(t, ws, "fetch", "-q", repo, onto)
			if _, err := forkGitOut(ws, "reset", "--hard", "--quiet", onto); err != nil {
				t.Fatal(err)
			}
			if err := resetFork(repo, ws, onto, onto, tip); err != nil {
				t.Fatal(err)
			}
			return ws
		},
		"review copy": func(t *testing.T, repo, ws string) string {
			candidate, err := prepareForkReviewCandidate(&config.Config{}, repo, ws, "art")
			if err != nil {
				t.Fatal(err)
			}
			defer candidate.cleanup()
			dir, head := t.TempDir(), forkspace.GitOut(candidate.dir, "rev-parse", "refs/heads/art")
			pointers, err := forkspace.CopyReviewCheckout(t.Context(), candidate.dir, dir, head, "art",
				forkspace.ForkLFS{Fork: ws, Project: repo, Onto: candidate.base})
			if err != nil {
				t.Fatal(err)
			}
			warnForkPointers("the copy the checks run on", pointers)
			return dir
		},
	}
	for name, route := range routes {
		for _, storage := range []string{"default", "shared"} {
			t.Run(name+" "+storage, func(t *testing.T) {
				repo, ws := lfsFork(t, "--global")
				pointer := stolenPointer(t, repo, ws)
				if storage == "shared" {
					moved := filepath.Join(t.TempDir(), "lfs")
					if err := os.CopyFS(moved, os.DirFS(filepath.Join(repo, ".git", "lfs"))); err != nil {
						t.Fatal(err)
					}
					git(t, repo, "config", "--global", "lfs.storage", moved)
				}
				var dir string
				said := captureStderr(t, func() { dir = route(t, repo, ws) })
				wantLFSFiles(t, dir, map[string]string{"leak.bin": pointer, "art.bin": "the fork's own picture"})
				if !strings.Contains(said, told) || !strings.Contains(said, `"leak.bin"`) {
					t.Errorf("nobody was told about the pointer:\n%s", said)
				}
				if name != "merge" {
					return
				}
				// The project's own file is no way out either: its next box, or a push, would carry it.
				wantLFSFiles(t, repo, map[string]string{"leak.bin": pointer, "art.bin": "the fork's own picture"})
				if !strings.Contains(said, "1 file is still Git LFS pointers — run git lfs pull in "+repo) {
					t.Errorf("nobody was told about the project's pointer:\n%s", said)
				}
			})
		}
	}
}

// Once a pointer the fork had no payload for has landed, the project's own commit names it. That gives
// its payload to no later fork, until a fork brings the payload itself.
func TestLandedPointerStaysAPointerInLaterForks(t *testing.T) {
	repo, ws := lfsFork(t, "--global")
	t.Setenv("GIT_LFS_SKIP_SMUDGE", "1") // the stand-in cannot copy payloads into a clone
	before, err := forkspace.Setup(repo, "before")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_LFS_SKIP_SMUDGE", "")
	pointer := stolenPointer(t, repo, ws)
	c := &Control{cfg: &config.Config{}}
	merge := func(name string) string {
		t.Helper()
		return captureStderr(t, func() {
			if landed, err := mergeOneForTest(t, c, repo, "", name, false); err != nil || !landed {
				t.Fatalf("merge of %s = %v, %v", name, landed, err)
			}
		})
	}
	merge("art")

	after, err := forkspace.Setup(repo, "after")
	if err != nil {
		t.Fatal(err)
	}
	wantLFSFiles(t, after, map[string]string{"leak.bin": pointer, "project.bin": "the project's new picture"})
	if status := nativeGitOut(t, after, "status", "--porcelain"); status != "" {
		t.Errorf("the new fork starts with changes:\n%s", status)
	}
	commitLFS(t, after, "after.bin", "made after the land")
	from := forkspace.ForkLFS{Fork: after, Project: repo, Onto: forkspace.GitOut(repo, "rev-parse", "HEAD")}
	dir := t.TempDir()
	pointers, err := forkspace.CopyReviewCheckout(t.Context(), after, dir, forkspace.GitOut(after, "rev-parse", "HEAD"), "after", from)
	if err != nil || strings.Join(pointers, " ") != "leak.bin" {
		t.Fatalf("copy leaves %q, %v", pointers, err)
	}
	wantLFSFiles(t, dir, map[string]string{"leak.bin": pointer, "project.bin": "the project's new picture", "after.bin": "made after the land"})

	commitLFS(t, before, "before.bin", "made before the land")
	merge("before")
	wantLFSFiles(t, before, map[string]string{"leak.bin": pointer, "art.bin": "the fork's own picture"})
	wantLFSFiles(t, repo, map[string]string{"leak.bin": pointer, "before.bin": "made before the land"})

	// Any file in the payload's place is not the payload.
	owner, err := forkspace.Setup(repo, "owner")
	if err != nil {
		t.Fatal(err)
	}
	commitLFS(t, owner, "mine.bin", "not the fork's to read")
	_, object := lfsPointer("not the fork's to read")
	writeTaskFile(t, filepath.Join(owner, object), "not the fork's to know")
	writeTaskFile(t, filepath.Join(owner, "mine.bin"), pointer)
	if landed, err := mergeOneForTest(t, c, repo, "", "owner", false); landed || err == nil || !strings.Contains(err.Error(), "is damaged") {
		t.Fatalf("merge of a made-up payload = %v, %v", landed, err)
	}
	writeTaskFile(t, filepath.Join(owner, object), "not the fork's to read")
	merge("owner")
	wantLFSFiles(t, repo, map[string]string{"mine.bin": "not the fork's to read"})
	if pointers, err := forkspace.CopyReviewCheckout(t.Context(), after, t.TempDir(), forkspace.GitOut(after, "rev-parse", "HEAD"), "after", from); err != nil || len(pointers) != 0 {
		t.Fatalf("a payload a fork brought stays out of later forks: %q, %v", pointers, err)
	}
}

// oldSecret is a project whose old.bin held another payload in its first commit than it does now.
func oldSecret(t *testing.T) (repo, first, pointer string) {
	t.Helper()
	repo = initRepo(t)
	writeTaskFile(t, filepath.Join(repo, ".gitattributes"), "*.bin filter=lfs diff=lfs merge=lfs -text\n")
	commitLFS(t, repo, "old.bin", "old secret")
	first = forkspace.GitOut(repo, "rev-parse", "HEAD")
	commitLFS(t, repo, "old.bin", "replaced")
	pointer, _ = lfsPointer("old secret")
	return repo, first, pointer
}

// conflictingWords commits a file that conflicts between the fork and the project.
func conflictingWords(t *testing.T, repo, ws string) {
	t.Helper()
	for dir, text := range map[string]string{repo: "the project's\n", ws: "the fork's\n"} {
		writeTaskFile(t, filepath.Join(dir, "words.txt"), text)
		git(t, dir, "add", "words.txt")
		git(t, dir, "commit", "-qm", "words")
	}
}

// A box can move its branch to any older commit of the project. The payloads that commit names are not
// where the fork's work starts, whatever the fork's own history says.
func TestForkResetToAnOldCommitGetsNoneOfItsPayloads(t *testing.T) {
	repo, first, pointer := oldSecret(t)
	ws, err := forkspace.Setup(repo, "art")
	if err != nil {
		t.Fatal(err)
	}
	git(t, ws, "reset", "-q", "--hard", first)
	conflictingWords(t, repo, ws)
	installLFSFilter(t, repo)
	said := captureStderr(t, func() {
		if landed, err := mergeOneForTest(t, &Control{cfg: &config.Config{}}, repo, "", "art", false); err == nil || landed {
			t.Fatalf("merge = %v, %v", landed, err)
		}
	})
	wantLFSFiles(t, ws, map[string]string{"old.bin": pointer})
	if !strings.Contains(said, "1 file is still a Git LFS pointer in ") || !strings.Contains(said, `"old.bin"`) {
		t.Errorf("nobody was told about the pointer:\n%s", said)
	}
}

// The commits co:op itself put the fork on are the project's, so a refused rebase puts their files back:
// the one the fork was made on, and the one its last rebase went onto.
func TestRefusedRebaseRestoresTheProjectsFilesAtTheForksBase(t *testing.T) {
	for _, rebased := range []bool{false, true} {
		t.Run(fmt.Sprintf("rebased=%v", rebased), func(t *testing.T) {
			repo, ws := lfsFork(t, "--global")
			want := "shared, first version"
			// The fork's own work and payloads are not the point here.
			if _, err := forkGitOut(ws, "reset", "-q", "--hard", "HEAD~2"); err != nil {
				t.Fatal(err)
			}
			// A box can leave its files as pointers and prune its store.
			prune := func(payload string) {
				t.Helper()
				if err := os.RemoveAll(filepath.Join(ws, ".git", "lfs")); err != nil {
					t.Fatal(err)
				}
				pointer, _ := lfsPointer(payload)
				writeTaskFile(t, filepath.Join(ws, "shared.bin"), pointer)
			}
			prune(want)
			if rebased {
				commitLFS(t, repo, "shared.bin", "shared, second version")
				want = "shared, second version"
				c := &Control{cfg: &config.Config{}}
				if err := c.rebaseForkOntoParent(repo, ws, "art", forkspace.GitOut(repo, "rev-parse", "HEAD"), nil); err != nil {
					t.Fatal(err)
				}
				prune(want)
			}
			commitLFS(t, repo, "shared.bin", "shared, last version")
			conflictingWords(t, repo, ws)
			if landed, err := mergeOneForTest(t, &Control{cfg: &config.Config{}}, repo, "", "art", false); err == nil || landed {
				t.Fatalf("merge = %v, %v", landed, err)
			}
			wantLFSFiles(t, ws, map[string]string{"shared.bin": want})
		})
	}
}

// The two ways back to a reviewed commit give the fork no payload that it only names.
func TestRestoredCandidateGetsNoPayloadItOnlyNames(t *testing.T) {
	// The reviewed work sits on an older commit of the project, which its box chose.
	candidate := func(t *testing.T) (repo, ws, pointer string, identity forkspace.Identity, c *Control) {
		repo, first, pointer := oldSecret(t)
		repo, ws, _, identity, c = prepareForkTaskCandidateIn(t, repo, "task-leak", false, func(t *testing.T, ws, id string) {
			git(t, ws, "reset", "-q", "--hard", first)
			writeTaskFile(t, filepath.Join(ws, "feature.txt"), "landed\n")
			git(t, ws, "add", "feature.txt")
			git(t, ws, "commit", "-qm", "work\n\nCoop-Task: "+id)
		}, nil)
		installLFSFilter(t, repo)
		return repo, ws, pointer, identity, c
	}
	check := func(t *testing.T, ws, pointer, said string) {
		t.Helper()
		wantLFSFiles(t, ws, map[string]string{"old.bin": pointer})
		if !strings.Contains(said, "1 file is still a Git LFS pointer in ") || !strings.Contains(said, `"old.bin"`) {
			t.Errorf("nobody was told about the pointer:\n%s", said)
		}
	}
	t.Run("red checks", func(t *testing.T) {
		repo, ws, pointer, identity, c := candidate(t)
		reviewed := forkspace.GitOut(ws, "rev-parse", "HEAD")
		c.gateOK = func(_, _, _ string) bool {
			wantLFSFiles(t, ws, map[string]string{"old.bin": "replaced"})
			return false
		}
		said := captureStderr(t, func() {
			if landed, err := mergeOneForTest(t, c, repo, "gate-img", identity.Name, false); landed || err == nil || !strings.Contains(err.Error(), "candidate restored") {
				t.Fatalf("merge = %v, %v", landed, err)
			}
		})
		if head := forkspace.GitOut(ws, "rev-parse", "HEAD"); head != reviewed {
			t.Fatalf("the fork is at %s, want %s", head, reviewed)
		}
		check(t, ws, pointer, said)
	})
	t.Run("interrupted rebase", func(t *testing.T) {
		repo, ws, pointer, identity, c := candidate(t)
		request := mergeConflictRecorded(t, c, repo, identity)
		reviewed, current, err := tasks.ReadForkCandidate(repo, identity)
		if err != nil || !current {
			t.Fatalf("candidate: %v", err)
		}
		if err := forkspace.GitFetchPinnedContext(t.Context(), repo, ws, request.Onto); err != nil {
			t.Fatal(err)
		}
		if _, err := forkGitOut(ws, "checkout", "--quiet", "--detach", request.Onto); err != nil {
			t.Fatal(err)
		}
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
		said := captureStderr(t, func() {
			if restored, err := c.RestoreRebaseBranch(repo, controller, reviewed, request, "coop fork task-leak --loop"); err != nil || !restored {
				t.Fatalf("restore = %v, %v", restored, err)
			}
		})
		check(t, ws, pointer, said)
	})
}

// Ctrl-C stops the reading of a payload, however large the fork made it, and the merge with it.
func TestCtrlCStopsPayloadWork(t *testing.T) {
	err := withPayloads(func(ctx context.Context) error {
		if err := syscall.Kill(os.Getpid(), syscall.SIGINT); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return nil // even work that then ends well does not let the merge go on
		case <-time.After(10 * time.Second):
			return errors.New("the signal did not end the work")
		}
	})
	if !errors.Is(err, errPayloadsInterrupted) {
		t.Fatalf("interrupted payload work = %v", err)
	}
	if err := withPayloads(func(ctx context.Context) error { return ctx.Err() }); err != nil {
		t.Fatalf("the next payload work = %v", err)
	}
}

// A merge killed before Git moved anything left pointers in the project's files, which its Git calls
// unchanged. The next merge says so, and one that fails by itself puts them back.
func TestInterruptedMergeNamesTheProjectsPointers(t *testing.T) {
	repo, ws := lfsFork(t, "--local")
	c := &Control{cfg: &config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}}
	from, to := forkspace.GitOut(repo, "rev-parse", "HEAD"), forkspace.GitOut(ws, "rev-parse", "HEAD")
	git(t, repo, "fetch", "-q", ws, "refs/heads/art:refs/heads/review/art")
	if err := forkspace.WriteMergeCheckout(repo, "art", forkspace.MergeCheckout{From: from, To: to}); err != nil {
		t.Fatal(err)
	}
	if refusal := interruptedCheckoutRefusal(repo); refusal != nil {
		t.Fatalf("a project with every payload in place is refused: %v", refusal)
	}
	if _, err := forkspace.DehydrateLFSFiles(t.Context(), repo, map[string]bool{"shared.bin": true}); err != nil {
		t.Fatal(err)
	}
	pointer, _ := lfsPointer("shared, first version")
	wantLFSFiles(t, repo, map[string]string{"shared.bin": pointer})
	if gitTrackedDirty(repo) {
		t.Fatal("the fixture's pointers show as changes")
	}
	code, err := c.ForkMerge([]string{"art", "--yes"})
	if text := requireBlock(t, code, err, ExitCheckoutChanged).Error(); !strings.Contains(text, `contents: "shared.bin"`) || !strings.Contains(text, "git lfs checkout") {
		t.Errorf("the refusal does not say what to do: %s", text)
	}
	if err := autoClean(repo); err == nil {
		t.Error("an automatic merge goes on over the pointers")
	}
}

func TestFailedFastForwardPutsTheProjectsLFSFilesBack(t *testing.T) {
	repo, ws := lfsFork(t, "--local")
	from := forkspace.GitOut(repo, "rev-parse", "HEAD")
	git(t, ws, "fetch", "-q", repo, from)
	if conflicts, err := RebaseOnHost(repo, ws, "art", from, ""); err != nil || len(conflicts) != 0 {
		t.Fatalf("rebase = %v, %v", conflicts, err)
	}
	writeTaskFile(t, filepath.Join(ws, "new.txt"), "new\n")
	git(t, ws, "add", "new.txt")
	git(t, ws, "commit", "-qm", "new")
	to := forkspace.GitOut(ws, "rev-parse", "HEAD")
	git(t, repo, "fetch", "-q", ws, "refs/heads/art:refs/heads/review/art")
	writeTaskFile(t, filepath.Join(repo, "new.txt"), "mine\n") // Git refuses to write over it
	if err := fastForward(repo, ws, "art", from, to, forkspace.SparseCheckout{}); err == nil {
		t.Fatal("the fast-forward replaced an untracked file")
	}
	wantLFSFiles(t, repo, map[string]string{"shared.bin": "shared, first version", "project.bin": "the project's new picture"})
	if _, kept, err := forkspace.ReadMergeCheckout(repo, "art"); kept || err != nil {
		t.Fatalf("the refused fast-forward left its record: %v, %v", kept, err)
	}
}

// Only the project's config sets up Git LFS, so co:op's Git sees every payload as a change. The refusal
// names what a person has to commit and no Git LFS file that holds its own payload.
func TestDirtyProjectRefusalNamesNoUnchangedLFSFile(t *testing.T) {
	repo, _ := lfsFork(t, "--local")
	writeTaskFile(t, filepath.Join(repo, "notes.txt"), "one\n")
	git(t, repo, "add", "notes.txt")
	git(t, repo, "commit", "-qm", "notes")
	writeTaskFile(t, filepath.Join(repo, "notes.txt"), "two\n")
	writeTaskFile(t, filepath.Join(repo, "new.txt"), "staged\n")
	git(t, repo, "add", "new.txt")
	writeTaskFile(t, filepath.Join(repo, "project.bin"), "edited since")
	dirty := readDirtyChanges(repo, false)
	if strings.Join(dirty.staged, " ") != "new.txt" || strings.Join(dirty.changed, " ") != "notes.txt project.bin" || len(dirty.conflicts) != 0 {
		t.Errorf("staged %q, changed %q, in conflict %q", dirty.staged, dirty.changed, dirty.conflicts)
	}
}

// A red gate puts the fork back on its reviewed commit, also where the rebase brought it LFS files.
func TestRedGateRestoresAForkWithLFSFiles(t *testing.T) {
	for _, scope := range []string{"--global", "--local"} {
		t.Run(scope, func(t *testing.T) {
			repo, ws, _, identity, c := prepareForkTaskCandidate(t, "task-lfs")
			reviewed := forkspace.GitOut(ws, "rev-parse", "HEAD")
			writeTaskFile(t, filepath.Join(repo, ".gitattributes"), "*.bin filter=lfs -text\n")
			commitLFS(t, repo, "project.bin", "the project's new picture")
			installLFSFilterIn(t, repo, scope)
			c.gateOK = func(_, _, _ string) bool {
				wantLFSFiles(t, ws, map[string]string{"project.bin": "the project's new picture"})
				return false
			}
			landed, err := mergeOneForTest(t, c, repo, "gate-img", identity.Name, false)
			if landed || err == nil || !strings.Contains(err.Error(), "candidate restored") {
				t.Fatalf("merge = %v, %v", landed, err)
			}
			if head := forkspace.GitOut(ws, "rev-parse", "HEAD"); head != reviewed || gitDirty(ws) || pathExists(filepath.Join(ws, "project.bin")) {
				t.Fatalf("the fork is at %s, want its reviewed commit %s and no changes", head, reviewed)
			}
			c.gateOK = func(_, _, _ string) bool { return true }
			if landed, err := mergeOneForTest(t, c, repo, "gate-img", identity.Name, false); err != nil || !landed {
				t.Fatalf("green retry = %v, %v", landed, err)
			}
		})
	}
}
