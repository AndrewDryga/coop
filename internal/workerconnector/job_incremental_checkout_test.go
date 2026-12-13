package workerconnector

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
	"github.com/AndrewDryga/coop/internal/workerproto"
)

// A worker once grew by 3 GB/hour staging repositories. Sharing the inode after a
// full checkout hides the transient writes. Git cannot write the large payload
// a second time under this limit; a hardlink into the private stage still works.
func TestSmallRevisionStagesWithoutRewritingUnchangedPayload(t *testing.T) {
	ctx := context.Background()
	remote, git := gitrepo.New(t)
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	stager := &privateJobSourceStager{transport: &jobSourceGrantFixture{}, stateRoot: root, remoteForTest: remote}
	write := func(path string, data []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(remote, path), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	stage := func(resolution time.Time) string {
		t.Helper()
		source := sourceAtResolution(t, remote, resolution)
		if err := stager.Stage(ctx, "job", source); err != nil {
			t.Fatal(err)
		}
		key, _ := source.StagingKey()
		return filepath.Join(root, "job-sources", key, "repository")
	}
	write(".gitattributes", []byte("* text=auto\n"))
	write("payload", bytes.Repeat([]byte("unchanged payload\n"), 64*1024))
	write("note", []byte("old\n"))
	write("mode", []byte("mode\n"))
	git("add", ".")
	git("commit", "-qm", "base")
	now := testJobSource().Binding.ResolvedAt
	first := stage(now)
	write("note", []byte("new\n"))
	git("update-index", "--chmod=+x", "mode")
	git("add", "note")
	git("commit", "-qm", "small revision")
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	// The wrapper runs Git by the path it was found at, so the program is still called "git":
	// on a Mac, /usr/bin/git picks its tool from that name and fails under any other.
	wrapper := "#!/bin/sh\nfor arg do\n  case \"$arg\" in checkout|checkout-index) ulimit -f 128 ;; esac\ndone\n" +
		"exec '" + strings.ReplaceAll(gitPath, "'", `'\''`) + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(wrapper), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	second := stage(now.Add(time.Minute))
	third := stage(now.Add(2 * time.Minute))
	for _, dir := range []string{second, third} {
		a, err := os.Stat(filepath.Join(first, "payload"))
		if err != nil {
			t.Fatal(err)
		}
		b, err := os.Stat(filepath.Join(dir, "payload"))
		if err != nil {
			t.Fatal(err)
		}
		if !os.SameFile(a, b) {
			t.Fatal("unchanged source payload has a second inode")
		}
		data, err := os.ReadFile(filepath.Join(dir, "note"))
		if err != nil || string(data) != "new\n" {
			t.Fatalf("changed payload: %q, %v", data, err)
		}
		mode, err := os.Stat(filepath.Join(dir, "mode"))
		if err != nil || mode.Mode()&0111 == 0 {
			t.Fatalf("new executable mode: %v, %v", mode, err)
		}
	}
	old, err := os.Stat(filepath.Join(first, "mode"))
	if err != nil || old.Mode()&0111 != 0 {
		t.Fatalf("seed mode changed: %v, %v", old, err)
	}
}

func sourceAtResolution(t *testing.T, remote string, resolution time.Time) workerproto.JobSource {
	t.Helper()
	ctx := context.Background()
	source := testJobSource()
	value := func(ref string) string {
		v, err := sourceGitValue(ctx, remote, "", "file", "rev-parse", ref)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	head := value("HEAD")
	source.Binding.SelectedCommit, source.Binding.BaseCommit, source.Binding.DefaultCommit = head, head, head
	source.Binding.AdmittedTree = value("HEAD^{tree}")
	source.Binding.ResolvedAt = resolution
	return source
}

// An unchanged blob can have different on-disk bytes after an attributes change.
// Keep both the original stage and Git's exact checkout conversions across revisions.
func TestIncrementalStagingPreservesGitConversionsAndTypeChanges(t *testing.T) {
	ctx := context.Background()
	remote, git := gitrepo.New(t)
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	stager := &privateJobSourceStager{transport: &jobSourceGrantFixture{}, stateRoot: root, remoteForTest: remote}
	write := func(path, contents string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(remote, path), []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	commitStage := func(message string) string {
		t.Helper()
		git("add", "-A")
		git("commit", "-qm", message)
		source := sourceAtResolution(t, remote, testJobSource().Binding.ResolvedAt)
		if err := stager.Stage(ctx, "job", source); err != nil {
			t.Fatal(err)
		}
		key, _ := source.StagingKey()
		return filepath.Join(root, "job-sources", key, "repository")
	}
	write("document.txt", "first\nsecond\n")
	write("alias", "regular")
	first := commitStage("base")
	write(".gitattributes", "*.txt text eol=crlf\n")
	second := commitStage("checkout with CRLF")
	if got, err := os.ReadFile(filepath.Join(second, "document.txt")); err != nil || string(got) != "first\r\nsecond\r\n" {
		t.Fatalf("adding checkout attributes produced %q, %v", got, err)
	}
	if err := os.Remove(filepath.Join(remote, "alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("document.txt", filepath.Join(remote, "alias")); err != nil {
		t.Fatal(err)
	}
	// Git's clean filter accepts LF as clean in a CRLF checkout. A damaged
	// seed can therefore match the raw blob while being wrong for the target.
	if err := os.WriteFile(filepath.Join(second, "document.txt"), []byte("first\nsecond\n"), 0600); err != nil {
		t.Fatal(err)
	}
	third := commitStage("change file to symlink")
	if target, err := os.Readlink(filepath.Join(third, "alias")); err != nil || target != "document.txt" {
		t.Fatalf("symlink target = %q, %v", target, err)
	}
	if err := os.Remove(filepath.Join(remote, ".gitattributes")); err != nil {
		t.Fatal(err)
	}
	fourth := commitStage("restore LF")
	for dir, want := range map[string]string{first: "first\nsecond\n", second: "first\nsecond\n", third: "first\r\nsecond\r\n", fourth: "first\nsecond\n"} {
		if got, err := os.ReadFile(filepath.Join(dir, "document.txt")); err != nil || string(got) != want {
			t.Errorf("checkout %s = %q, %v, want %q", dir, got, err, want)
		}
	}
}

// A failed Git checkout must leave no usable receipt or partial stage. The old
// stage remains usable while a later delivery retries the original pinned commit.
func TestInterruptedIncrementalCheckoutCanBeRetried(t *testing.T) {
	ctx := context.Background()
	remote, first := backgroundStagingFixture(t)
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	stager := &privateJobSourceStager{transport: &jobSourceGrantFixture{}, stateRoot: root, remoteForTest: remote}
	if err := stager.Stage(ctx, "job", first); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(remote, "code"), []byte("new revision"), 0600); err != nil {
		t.Fatal(err)
	}
	git := exec.Command("git", "-C", remote, "commit", "-qam", "small change")
	if out, err := git.CombinedOutput(); err != nil {
		t.Fatalf("commit: %s %v", out, err)
	}
	next := sourceAtResolution(t, remote, first.Binding.ResolvedAt.Add(time.Minute))
	key, _ := next.StagingKey()
	parent := filepath.Join(root, "job-sources")
	bin := t.TempDir()
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(gitPath, filepath.Join(bin, "real-git")); err != nil {
		t.Fatal(err)
	}
	wrapper := "#!/bin/sh\nfor arg do\n [ \"$arg\" = checkout-index ] && exit 47\ndone\nexec \"${0%/*}/real-git\" \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(wrapper), 0700); err != nil {
		t.Fatal(err)
	}
	original := os.Getenv("PATH")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+original)
	if err := stager.Stage(ctx, "job", next); err == nil {
		t.Fatal("a failed checkout published a stage")
	}
	if _, err := os.Lstat(filepath.Join(parent, key)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected receipt after checkout failed: %v", err)
	}
	if paths, err := filepath.Glob(filepath.Join(parent, ".source-*")); err != nil || len(paths) != 0 {
		t.Fatalf("partial stages after checkout failed: %v, %v", paths, err)
	}
	t.Setenv("PATH", original)
	if err := stager.Stage(ctx, "job", next); err != nil {
		t.Fatal(err)
	}
	oldKey, _ := first.StagingKey()
	for k, want := range map[string]string{oldKey: "staged in the background", key: "new revision"} {
		if got, err := os.ReadFile(filepath.Join(parent, k, "repository", "code")); err != nil || string(got) != want {
			t.Errorf("stage %s = %q, %v, want %q", k, got, err, want)
		}
	}
}

// GC may rename a stage out of its public path before deleting its contents.
// A still-open directory can read those contents even after the name has gone.
func TestIncrementalCheckoutCanMaterializeFromGitAfterSeedRename(t *testing.T) {
	parent := t.TempDir()
	seed := filepath.Join(parent, "seed")
	if err := os.Mkdir(seed, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, "empty"), nil, 0444); err != nil {
		t.Fatal(err)
	}
	from, err := os.OpenRoot(seed)
	if err != nil {
		t.Fatal(err)
	}
	defer from.Close()
	to, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer to.Close()
	if err := os.Rename(seed, filepath.Join(parent, "discard")); err != nil {
		t.Fatal(err)
	}
	const emptyBlob = "e69de29bb2d1d6434b8b29ae775ad8c2e48c5391"
	installed, err := linkGitBlob(context.Background(), from, to, "empty", emptyBlob, false, make([]byte, 256))
	if err != nil || installed {
		t.Fatalf("vanished seed should leave its file for Git: installed=%v, err=%v", installed, err)
	}
}
