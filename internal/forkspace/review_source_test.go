package forkspace

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestObserveReviewSource(t *testing.T) {
	for _, kind := range []string{"link", "gitlink", "conflict", "linked worktree"} {
		t.Run(kind, func(t *testing.T) {
			repo, git := viewTestRepo(t)
			save := func(value string) {
				if err := os.WriteFile(filepath.Join(repo, "tracked.txt"), []byte(value), 0600); err != nil {
					t.Fatal(err)
				}
			}
			link := func(target string) {
				path := filepath.Join(repo, "link")
				if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
					t.Fatal(err)
				}
				if err := os.Symlink(target, path); err != nil {
					t.Fatal(err)
				}
			}
			change := save
			switch kind {
			case "link":
				link("base")
				git("add", "link")
				git("commit", "-qm", "link")
				change = link
			case "gitlink":
				sub, _ := viewTestRepo(t)
				git("-c", "protocol.file.allow=always", "submodule", "add", "-q", sub, "child")
				git("commit", "-qm", "child")
				change = func(name string) {
					git("-C", "child", "-c", "user.name=Test", "-c", "user.email=test@example.org", "commit", "--allow-empty", "-qm", name)
				}
			case "conflict":
				git("switch", "-qc", "topic")
				save("topic")
				git("commit", "-qam", "topic")
				git("switch", "-q", "main")
				save("main")
				git("commit", "-qam", "main")
				if err := exec.Command("git", "-C", repo, "merge", "--no-edit", "topic").Run(); err == nil {
					t.Fatal("expected conflict")
				}
			case "linked worktree":
				repo = filepath.Join(t.TempDir(), "linked")
				git("worktree", "add", "--detach", "-q", repo, "HEAD")
			}
			observe := func() string {
				t.Helper()
				_, _, state, err := ObserveReviewSource(t.Context(), repo)
				if err != nil || state == "" {
					t.Fatalf("no tracked state: %v", err)
				}
				if kind == "conflict" && !strings.HasPrefix(state, "u ") {
					t.Fatal("missing conflict stages")
				}
				return state
			}
			change("one")
			before := observe()
			if observe() != before {
				t.Error("unmodified review became stale")
			}
			change("two")
			if observe() == before {
				t.Error("different review still current")
			}
		})
	}
}

func TestReviewEditsBounds(t *testing.T) {
	repo, _ := viewTestRepo(t)
	file := filepath.Join(repo, "tracked.txt")
	if err := os.Truncate(file, 2<<30); err != nil {
		t.Fatal(err)
	}
	const row = "1 .M N... 100644 100644 100644 a b tracked.txt\x00"
	read := func() string {
		state, err := reviewEdits(t.Context(), repo, row, 1024)
		if err != nil {
			t.Fatal(err)
		}
		return state
	}
	if err := os.Mkdir(filepath.Join(repo, "child"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := reviewEdits(t.Context(), repo, "1 .M SC.. 160000 160000 160000 a b child\x00", 1024); err == nil {
		t.Fatal("missing module metadata resolved to its parent")
	}
	first := read()
	if first != read() {
		t.Fatal("reading changed the observation")
	}
	if err := os.Rename(file, file+"-old"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("before\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(file, 2<<30); err != nil {
		t.Fatal(err)
	}
	if first == read() {
		t.Fatal("same-size replacement kept review current")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := reviewEdits(ctx, repo, row, 1024); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
}

func TestObserveReviewSourceBindsHiddenEdits(t *testing.T) {
	for _, flag := range []string{"--assume-unchanged", "--skip-worktree"} {
		t.Run(flag, func(t *testing.T) {
			repo, git := viewTestRepo(t)
			git("update-index", "--split-index")
			git("update-index", flag, "tracked.txt")
			read := func() string {
				t.Helper()
				data, err := os.ReadFile(filepath.Join(repo, ".git", "index"))
				if err != nil {
					t.Fatal(err)
				}
				return string(data)
			}
			index := read()
			observe := func() string {
				t.Helper()
				_, _, value, err := ObserveReviewSource(t.Context(), repo)
				if err != nil {
					t.Fatal(err)
				}
				return value
			}
			if observe() != "" {
				t.Fatal("clean checkout reported changes")
			}
			file := filepath.Join(repo, "tracked.txt")
			if flag == "--skip-worktree" {
				if err := os.Remove(file); err != nil {
					t.Fatal(err)
				}
				if observe() != "" {
					t.Fatal("missing sparse entry reported as deleted")
				}
			}
			var last string
			for _, content := range []string{"first!\n", "other!\n"} {
				if err := os.WriteFile(file, []byte(content), 0600); err != nil {
					t.Fatal(err)
				}
				current := observe()
				if current == last || !strings.Contains(current, "tracked.txt") {
					t.Fatalf("missed change under %s", flag)
				}
				last = current
			}
			if read() != index {
				t.Fatal("observation rewrote the split index")
			}
		})
	}
}
