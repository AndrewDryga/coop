package forkctl

import (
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
	dir := t.TempDir()
	clean := `#!/bin/sh
f=$(mktemp); trap 'rm -f "$f"' EXIT; cat >"$f"
if head -c 8 "$f" | grep -q '^version '; then cat "$f"; exit; fi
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
		git(t, repo, "config", "--global", "filter.lfs."+name, "'"+path+"'")
	}
	git(t, repo, "config", "--global", "filter.lfs.required", "true")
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
