package forkspace

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

// Real Git LFS removes a stored payload when a checkout meets a pointer to it with another size. co:op refuses
// each form of a pointer that does it, and none of those that leave the payload.
func TestGitLFSRemovesAPayloadForAWrongSize(t *testing.T) {
	const payload = "the project's picture"
	pointer := lfsTestPointer(payload)
	named := "version https://git-lfs.github.com/spec/v1\noid sha256:" + pointer.OID + "\n"
	forms := map[string]struct {
		text    string
		removes bool
	}{
		"right size":      {string(pointer.data), false},
		"wrong size":      {named + "size 99\n", true},
		"size zero":       {named + "size 0\n", true},
		"sign":            {named + "size +99\n", true},
		"leading zero":    {named + "size 099\n", true},
		"space after":     {named + "size 99  \n", true},
		"CRLF":            {strings.ReplaceAll(named+"size 99\n", "\n", "\r\n"), true},
		"blank lines":     {"\n" + strings.ReplaceAll(named, "\n", "\n\n") + "size 99\n\n", true},
		"hawser":          {strings.Replace(named, "git-lfs", "hawser", 1) + "size 99\n", true},
		"extension":       {strings.Replace(named, "oid", "ext-0-foo sha256:"+strings.Repeat("0", 64)+"\noid", 1) + "size 99\n", true},
		"negative size":   {named + "size -5\n", false},
		"no number":       {named + "size 99x\n", false},
		"too large":       {named + "size 99999999999999999999999\n", false},
		"no size":         {named, false},
		"another content": {strings.Replace(named, pointer.OID, strings.Repeat("0", 64), 1) + "size 99\n", false},
	}
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	settings := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(settings, []byte("[filter \"lfs\"]\n\tclean = git-lfs clean -- %f\n\tsmudge = git-lfs smudge -- %f\n\tprocess = git-lfs filter-process\n\trequired = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", settings)
	_, missing := exec.LookPath("git-lfs")
	repo, git := gitrepo.NewCommitted(t)
	if err := os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("*.bin filter=lfs -text\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", ".gitattributes")
	object := filepath.Join(repo, lfsObjectPath(pointer.OID))
	for name, form := range forms {
		t.Run(name, func(t *testing.T) {
			storePayload(t, repo, payload)
			sizes, err := openLFSSizes(t.Context(), repo)
			if err != nil {
				t.Fatal(err)
			}
			if oid, size, ok := namedLFSSize([]byte(form.text)); ok {
				err = sizes.check(t.Context(), "a.bin", oid, size)
			}
			var wrong *LFSSizeError
			if errors.As(err, &wrong) != form.removes || err != nil && wrong == nil {
				t.Errorf("co:op says %v", err)
			}
			if missing != nil {
				return
			}
			text := filepath.Join(t.TempDir(), "pointer")
			if err := os.WriteFile(text, []byte(form.text), 0o644); err != nil {
				t.Fatal(err)
			}
			run := func(args ...string) (string, error) {
				cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
				cmd.Env = append(gitrepo.Environ(), "GIT_CONFIG_GLOBAL="+settings)
				out, err := cmd.CombinedOutput()
				return strings.TrimSpace(string(out)), err
			}
			blob, err := run("hash-object", "-w", "--no-filters", text)
			if err != nil {
				t.Fatal(blob, err)
			}
			if out, err := run("update-index", "--add", "--cacheinfo", "100644,"+blob+",a.bin"); err != nil {
				t.Fatal(out, err)
			}
			if err := os.Remove(filepath.Join(repo, "a.bin")); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
			out, _ := run("checkout", "--", "a.bin") // fails where Git LFS then finds no payload
			if _, err := os.Lstat(object); errors.Is(err, os.ErrNotExist) != form.removes {
				t.Errorf("Git LFS removed the payload: %t, want %t\n%s", errors.Is(err, os.ErrNotExist), form.removes, out)
			}
		})
	}
	if missing != nil {
		t.Skip("git-lfs is not installed: what it does with the payload is not checked")
	}
}

// The project's Git LFS can keep its payloads in another folder. A damaged file there says nothing about the
// pointer.
func TestWrongLFSSizeInEachStore(t *testing.T) {
	const payload = "the project's picture"
	pointer := lfsTestPointer(payload)
	for _, scope := range []string{"--global", "--local"} {
		repo, git := gitrepo.NewCommitted(t)
		settings, store := filepath.Join(t.TempDir(), "gitconfig"), t.TempDir()
		t.Setenv("GIT_CONFIG_GLOBAL", settings)
		if scope == "--global" {
			if err := os.WriteFile(settings, []byte("[lfs]\n\tstorage = "+store+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		} else {
			git("config", scope, "lfs.storage", store)
		}
		object := lfsStoredObject(store, pointer.OID)
		if err := os.MkdirAll(filepath.Dir(object), 0o755); err != nil {
			t.Fatal(err)
		}
		for stored, want := range map[string]bool{payload: true, "damaged": false} {
			if err := os.WriteFile(object, []byte(stored), 0o600); err != nil {
				t.Fatal(err)
			}
			sizes, err := openLFSSizes(t.Context(), repo)
			if err != nil {
				t.Fatal(err)
			}
			if err := sizes.check(t.Context(), "a.bin", pointer.OID, 99); (err != nil) != want {
				t.Errorf("%s storage with %q: %v", scope, stored, err)
			}
		}
	}
}

// A store that cannot be read stops the pointer, and the reason names the file.
func TestUnreadableLFSStoreNamesTheFile(t *testing.T) {
	store := t.TempDir()
	pointer := lfsTestPointer("a picture")
	folder := filepath.Join(store, "objects", pointer.OID[:2])
	if err := os.MkdirAll(filepath.Dir(folder), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(folder, nil, 0o600); err != nil { // no folder, for root too
		t.Fatal(err)
	}
	if err := (lfsSizes{[]string{store}}).check(t.Context(), "art/a.bin", pointer.OID, 1); err == nil || !strings.Contains(err.Error(), `"art/a.bin"`) {
		t.Fatalf("check = %v", err)
	}
}

// Commits that go to the project's branch without a land are checked whole, also a version that a later commit
// replaces.
func TestPublishedCommitsWithAWrongLFSSize(t *testing.T) {
	repo, fork, _, _, _, forkCommit := pulledFork(t, pulledPayload)
	pointer := lfsTestPointer(pulledPayload)
	base := GitOut(fork, "rev-parse", "HEAD")
	forkCommit("a.bin", string(pointer.data))
	right := GitOut(fork, "rev-parse", "HEAD")
	forkCommit("a.bin", strings.Replace(string(pointer.data), "size ", "size 1", 1))
	last := forkCommit("a.bin", "replaced")
	if err := WithholdAbsentLFS(t.Context(), fork, repo, base, right); err != nil {
		t.Fatalf("the right size: %v", err)
	}
	var wrong *LFSSizeError
	if err := WithholdAbsentLFS(t.Context(), fork, repo, right, last); !errors.As(err, &wrong) || wrong.Path != "a.bin" {
		t.Fatalf("a wrong size: %v", err)
	}
}
