package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
	"github.com/AndrewDryga/coop/internal/testutil/lfsrepo"
)

// Only a person's yes at a terminal gives boxes a payload that an agent named without having it.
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
	if err := printLFS(&text, list(), "", false); err != nil || !strings.Contains(text.String(), hash+"  leak.bin, windows.bin\n") || strings.Contains(text.String(), "kept.bin") {
		t.Fatalf("%v:\n%s", err, &text)
	}
	var got lfsJSON
	if err := printLFS(&doc, list(), "", true); err != nil || json.Unmarshal(doc.Bytes(), &got) != nil || got.Version != 1 ||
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
	if err := printLFS(&doc, list(), "", true); err != nil || !strings.Contains(doc.String(), `"withheld": []`) || strings.Contains(doc.String(), "waiting") {
		t.Fatalf("%v:\n%s", err, &doc)
	}
}

// While co:op cannot read a fork, boxes get every Git LFS file as a pointer, and the list says why.
func TestLFSListSaysWhyFilesWait(t *testing.T) {
	const why = "co:op cannot read which Git LFS files fork perf names"
	var doc bytes.Buffer
	var got lfsJSON
	if err := printLFS(&doc, nil, why, true); err != nil || json.Unmarshal(doc.Bytes(), &got) != nil || got.Waiting != why {
		t.Fatalf("%v:\n%s", err, &doc)
	}
	said := captureStderr(t, func() {
		if err := printLFS(&doc, nil, why, false); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(said, "perf") || strings.Contains(said, "Boxes get every") {
		t.Fatalf("said %q", said)
	}
}

func TestLFSRefusesAnythingThatAnswersForThePerson(t *testing.T) {
	a := &app{}
	for _, args := range [][]string{{"release"}, {"release", "--yes"}, {"release", "a.bin", "--yes"}, {"--yes"}, {"nope"}, {"--json", "x"}} {
		if code, err := a.cmdLFS(args); code != 2 || err == nil {
			t.Errorf("coop lfs %v: exit %d, %v", args, code, err)
		}
	}
}
