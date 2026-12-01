package forkspace

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestStagedWritableForkKeepsPinnedBytesModesAndPrivateHistory(t *testing.T) {
	repo := committedSetupRepo(t)
	files := map[string]string{".gitattributes": "converted text eol=crlf\n", "converted": "line\n", "ordinary": "pinned\n", "wrong": "original\n", "executable": "#!/bin/sh\n"}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(data), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(filepath.Join(repo, "executable"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("ordinary", filepath.Join(repo, "link")); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "add", ".")
	gitIn(t, repo, "commit", "-qm", "payload")
	commit, err := gitOutputContext(t.Context(), repo, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(repo, "ordinary"), 0444); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "wrong"), []byte("unexpected\n"), 0644); err != nil {
		t.Fatal(err)
	}
	ws, err := SetupStagedWritableContext(t.Context(), repo, "writer", commit)
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"ordinary": "pinned\n", "converted": "line\r\n", "wrong": "original\n", "link": "pinned\n"} {
		got, err := os.ReadFile(filepath.Join(ws, name))
		if err != nil || !bytes.Equal(got, []byte(want)) {
			t.Fatalf("%s = %q, %v, want %q", name, got, err, want)
		}
	}
	for _, name := range []string{"ordinary", "executable", ".git/config", ".git/HEAD"} {
		a, err := os.Stat(filepath.Join(ws, name))
		if err != nil {
			t.Fatal(err)
		}
		b, err := os.Stat(filepath.Join(repo, name))
		if err != nil {
			t.Fatal(err)
		}
		if os.SameFile(a, b) || a.Mode().Perm()&0200 == 0 {
			t.Fatalf("%s shares an inode or is read-only: %s", name, a.Mode())
		}
		if name == "executable" && a.Mode().Perm()&0100 == 0 {
			t.Fatal("lost executable mode")
		}
	}
	gitIn(t, ws, "diff", "--exit-code")
	if err := os.WriteFile(filepath.Join(ws, "ordinary"), []byte("worker edit"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(ws, "ordinary"), 0600); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(repo, "ordinary")); err != nil || string(data) != "pinned\n" {
		t.Fatalf("workspace edit changed seed: %q, %v", data, err)
	}
	gitIn(t, ws, "commit", "-qam", "session edit")
	gitIn(t, ws, "rev-parse", "--verify", "HEAD^")
}

func TestStagedWritableForkHonorsConfiguredCRLF(t *testing.T) {
	repo := committedSetupRepo(t)
	for path, contents := range map[string]string{".gitattributes": "document text=auto\n", "document": "line\n", "plain": "line\n"} {
		if err := os.WriteFile(filepath.Join(repo, path), []byte(contents), 0644); err != nil {
			t.Fatal(err)
		}
	}
	gitIn(t, repo, "add", ".")
	gitIn(t, repo, "commit", "-qm", "LF source")
	pin, err := gitOutputContext(t.Context(), repo, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	for key, value := range map[string]string{"core.autocrlf": "true", "core.eol": "crlf"} {
		t.Run(key, func(t *testing.T) {
			ws := filepath.Join(t.TempDir(), "checkout")
			if err := GitClonePinnedContext(t.Context(), repo, ws, pin); err != nil {
				t.Fatal(err)
			}
			gitIn(t, ws, "config", key, value)
			gitIn(t, ws, "update-ref", "refs/heads/worker", pin)
			if err := checkoutStagedWritable(t.Context(), repo, ws, "worker", pin); err != nil {
				t.Fatal(err)
			}
			for _, path := range []string{"document", "plain"} {
				want := "line\r\n"
				if key == "core.eol" && path == "plain" {
					want = "line\n"
				}
				if got, err := os.ReadFile(filepath.Join(ws, path)); err != nil || string(got) != want {
					t.Errorf("%s: %q, %v, want %q", path, got, err, want)
				}
			}
		})
	}
}
