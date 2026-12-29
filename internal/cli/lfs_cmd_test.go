package cli

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
	"github.com/AndrewDryga/coop/internal/testutil/lfsrepo"
)

// Only a person's yes gives boxes a payload that an agent named without having it.
func TestLFSListsAndReleasesAWithheldFile(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo, git := gitrepo.NewCommitted(t)
	lfsrepo.CommitWithheld(t, repo)
	list := func() []forkspace.WithheldLFSFile {
		t.Helper()
		files, waits, err := forkspace.WithheldLFSList(t.Context(), repo)
		if err != nil || waits != "" {
			t.Fatal(err)
		}
		return files
	}
	_, object := lfsrepo.Pointer(lfsrepo.Secret)
	hash := filepath.Base(object)
	// Git LFS also fills a pointer with CRLF line ends. The person must still find the file here.
	pointer, _ := lfsrepo.Pointer(lfsrepo.Secret)
	if err := os.WriteFile(filepath.Join(repo, "windows.bin"), []byte(strings.ReplaceAll(pointer, "\n", "\r\n")), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "windows.bin")
	git("commit", "-qm", "windows", "--only", "windows.bin")
	var text, doc bytes.Buffer
	if err := printLFS(&text, repo, list(), "", false); err != nil || !strings.Contains(text.String(), hash+"  leak.bin, windows.bin\n") || strings.Contains(text.String(), "kept.bin") {
		t.Fatalf("%v:\n%s", err, &text)
	}
	var got lfsJSON
	if err := printLFS(&doc, repo, list(), "", true); err != nil || json.Unmarshal(doc.Bytes(), &got) != nil || got.Version != 1 ||
		len(got.Withheld) != 1 || got.Withheld[0].SHA256 != hash || strings.Join(got.Withheld[0].Paths, " ") != "leak.bin windows.bin" {
		t.Fatalf("%v:\n%s", err, &doc)
	}
	asked := ""
	no := func(prompt string) bool { asked = prompt; return false }
	for name, answer := range map[string]func(string) bool{"no terminal": nil, "no": no} {
		if code, _ := releaseLFS(t.Context(), repo, list(), "leak.bin", answer); code == 0 || len(list()) != 1 {
			t.Fatalf("%s: exit %d, list %v", name, code, list())
		}
	}
	if !strings.Contains(asked, "leak.bin") || !strings.Contains(asked, hash) {
		t.Fatalf("asked %q", asked)
	}
	yes := func(string) bool { return true }
	if code, err := releaseLFS(t.Context(), repo, list(), "kept.bin", yes); code == 0 || err == nil || len(list()) != 1 {
		t.Fatalf("a file that is not on the list: exit %d, %v", code, err)
	}
	if code, err := releaseLFS(t.Context(), repo, list(), hash, yes); code != 0 || err != nil || len(list()) != 0 {
		t.Fatalf("exit %d, %v, list %v", code, err, list())
	}
	doc.Reset()
	if err := printLFS(&doc, repo, list(), "", true); err != nil || !strings.Contains(doc.String(), `"withheld": []`) || strings.Contains(doc.String(), "waiting") {
		t.Fatalf("%v:\n%s", err, &doc)
	}
}

// While co:op cannot read a fork, boxes get every Git LFS file as a pointer, and the list says why.
func TestLFSListSaysWhyFilesWait(t *testing.T) {
	const repo = "/p"
	const why = "co:op cannot read which Git LFS files fork perf names"
	var doc bytes.Buffer
	var got lfsJSON
	if err := printLFS(&doc, repo, nil, why, true); err != nil || json.Unmarshal(doc.Bytes(), &got) != nil || got.Waiting != why {
		t.Fatalf("%v:\n%s", err, &doc)
	}
	said := captureStderr(t, func() {
		if err := printLFS(&doc, repo, nil, why, false); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(said, "perf") || strings.Contains(said, "Boxes get every") {
		t.Fatalf("said %q", said)
	}
}

func TestLFSRefusesAnythingThatAnswersForThePerson(t *testing.T) {
	a := &app{}
	for _, args := range [][]string{
		{"release"}, {"release", "--yes"}, {"release", "a.bin", "--yes"}, {"--yes"}, {"nope"}, {"--json", "x"},
		{"release", "a.bin", "--digest", "d"}, {"release", "a.bin", "--digest", "--yes"}, {"release", "a.bin", "--digest=", "--yes"},
		{"release", "--digest", "d", "--yes"}, {"release", "a.bin", "b.bin", "--digest", "d", "--yes"}, {"release", "a.bin", "--force"},
		{"release", "a.bin", "--digest", "d", "--digest", "d", "--yes"}, {"release", "a.bin", "--digest", "d", "--yes", "--yes"},
	} {
		if code, err := a.cmdLFS(args); code != 2 || err == nil {
			t.Errorf("coop lfs %v: exit %d, %v", args, code, err)
		}
	}
}

// The Mac app answers for one entry that it showed. Another list, hash or project, and a box, release nothing.
func TestLFSReleasesOnlyWhatAProgramShowed(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("COOP_BOX", "")
	t.Setenv(box.ControllerJobEnv, "")
	repo, git := gitrepo.NewCommitted(t)
	lfsrepo.CommitWithheld(t, repo)
	repo, err := box.ResolveRepo(repo)
	if err != nil {
		t.Fatal(err)
	}
	a := &app{cfg: &config.Config{RepoOverride: repo}}
	shown := func() lfsFileJSON {
		t.Helper()
		var doc lfsJSON
		out := captureStdout(t, func() {
			if code, err := a.cmdLFS([]string{"--json"}); code != 0 || err != nil {
				t.Fatalf("exit %d, %v", code, err)
			}
		})
		if err := json.Unmarshal([]byte(out), &doc); err != nil || len(doc.Withheld) != 1 {
			t.Fatalf("%v:\n%s", err, out)
		}
		return doc.Withheld[0]
	}
	stale := shown()
	if strings.Join(stale.PathsDisplay, " ") != "leak.bin" || len(stale.Digest) != 64 {
		t.Fatalf("listed %+v", stale)
	}
	// The same contents under one more name are not what the person saw.
	pointer, _ := lfsrepo.Pointer(lfsrepo.Secret)
	if err := os.WriteFile(filepath.Join(repo, "more.bin"), []byte(pointer), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "more.bin")
	git("commit", "-qm", "more", "--only", "more.bin")
	now := shown()
	refused := func(name, target, digest string) {
		t.Helper()
		if code, err := a.cmdLFS([]string{"release", target, "--digest", digest, "--yes"}); code == 0 || err == nil {
			t.Errorf("%s: exit %d, %v", name, code, err)
		}
		if got := shown(); got.Digest != now.Digest {
			t.Fatalf("%s changed the list to %+v", name, got)
		}
	}
	refused("a stale digest", now.SHA256, stale.Digest)
	refused("a wrong digest", now.SHA256, strings.Repeat("0", 64))
	refused("another project's digest", now.SHA256, lfsDigest(t.TempDir(), now.WithheldLFSFile))
	refused("an unknown hash", strings.Repeat("a", 64), now.Digest)
	refused("a file name", "more.bin", now.Digest)
	for _, name := range []string{"COOP_BOX", box.ControllerJobEnv} {
		t.Setenv(name, "1")
		refused(name, now.SHA256, now.Digest)
		t.Setenv(name, "")
	}
	if code, err := a.cmdLFS([]string{"release", now.SHA256, "--digest", now.Digest, "--yes"}); code != 0 || err != nil {
		t.Fatalf("exit %d, %v", code, err)
	}
	if files, _, err := forkspace.WithheldLFSList(t.Context(), repo); err != nil || len(files) != 0 {
		t.Fatalf("%v, list %v", err, files)
	}
}

// A released file still waits while co:op cannot read a fork, so neither form says that new boxes get it.
func TestLFSReleaseSaysWhyTheFileWaits(t *testing.T) {
	for _, form := range []string{"terminal", "digest"} {
		t.Run(form, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			repo, _ := gitrepo.NewCommitted(t)
			lfsrepo.CommitWithheld(t, repo)
			fork, err := forkspace.Setup(repo, "perf")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(filepath.Join(fork, ".git", "HEAD")); err != nil {
				t.Fatal(err)
			}
			files, waits, err := forkspace.WithheldLFSList(t.Context(), repo)
			if err != nil || waits == "" || len(files) != 1 {
				t.Fatalf("list %v, waits %q, %v", files, waits, err)
			}
			said := captureStderr(t, func() {
				code, err := 0, error(nil)
				if form == "digest" {
					code, err = releaseShownLFS(t.Context(), repo, files, files[0].SHA256, lfsDigest(repo, files[0]))
				} else {
					code, err = releaseLFS(t.Context(), repo, files, "leak.bin", func(string) bool { return true })
				}
				if code != 0 || err != nil {
					t.Errorf("exit %d, %v", code, err)
				}
			})
			if !strings.Contains(said, waits) || !strings.Contains(said, "leak.bin") || strings.Contains(said, "New boxes get") {
				t.Errorf("said %q", said)
			}
			if files, _, err := forkspace.WithheldLFSList(t.Context(), repo); err != nil || len(files) != 0 {
				t.Errorf("%v, list %v", err, files)
			}
		})
	}
}

// Every tool that co:op gives an agent runs in other code, so none of it may release a file.
func TestOnlyCoopLFSReleasesAWithheldFile(t *testing.T) {
	var callers []string
	for _, dir := range []string{"..", filepath.Join("..", "..", "cmd")} {
		if err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			source, err := os.ReadFile(path)
			if err == nil && (strings.Contains(string(source), "ReleaseWithheldLFS(") || strings.Contains(string(source), "saveLFSRelease(")) {
				callers = append(callers, filepath.ToSlash(path))
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	if got := strings.Join(callers, " "); got != "../cli/lfs_cmd.go ../forkspace/lfs_release.go" {
		t.Fatalf("released in %s", got)
	}
}
