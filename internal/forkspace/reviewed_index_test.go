package forkspace

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestReviewedIndexUpdate(t *testing.T) {
	for _, mode := range []string{"replay", "concurrent", "locked", "invalid", "skip-worktree", "split", "global"} {
		t.Run(mode, func(t *testing.T) {
			repo, git := viewTestRepo(t)
			out := func(args ...string) string { return strings.TrimSpace(string(readOut(t, repo, args...))) }
			write := func(name, data string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(repo, name), []byte(data), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			base := out("rev-parse", "HEAD")
			git("tag", "keep")
			write("one", "first")
			write("two", "second")
			git("add", "one", "two")
			u := ReviewedIndexUpdate{Before: base, After: out("write-tree")}
			git("read-tree", base)
			if mode == "skip-worktree" {
				git("update-index", "--skip-worktree", "tracked.txt")
			} else {
				write("tracked.txt", "partial")
				git("add", "tracked.txt")
			}
			if mode == "global" {
				if err := os.WriteFile(os.Getenv("GIT_CONFIG_GLOBAL"), []byte("[core]\n splitIndex = true\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "split" {
				git("update-index", "--split-index")
			}
			write("tracked.txt", "later")
			write("two", "new save")
			if err := u.Check(t.Context(), repo); err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "concurrent":
				git("add", "two")
			case "locked":
				write(".git/index.lock", "busy")
			case "invalid":
				u.After = "HEAD"
			}
			apply := func() error {
				version, err := IndexGeneration(t.Context(), repo)
				if err != nil {
					t.Fatal(err)
				}
				return u.Apply(t.Context(), repo, version, func() bool { return true })
			}
			staged := out("ls-files", "-sv")
			if mode == "replay" || mode == "skip-worktree" || mode == "split" || mode == "global" {
				for range 2 {
					if err := apply(); err != nil {
						t.Fatal(err)
					}
					if mode == "split" || mode == "global" {
						if _, err := ObserveGit(t.Context(), repo, "ls-files", "--stage"); err != nil {
							t.Fatal(err)
						}
						if mode == "global" && out("config", "--global", "--get", "core.splitIndex") != "true" {
							t.Fatal("user preference changed")
						}
					}
					if out("show", ":one") != "first" || out("show", ":two") != "second" || out("ls-files", "-sv", "tracked.txt") != staged {
						t.Fatalf("wrong index after apply: %s", out("ls-files", "-sv"))
					}
				}
			} else {
				if mode != "locked" && u.Check(t.Context(), repo) == nil {
					t.Fatal("preflight accepted incompatible change")
				}
				if err := apply(); err == nil || out("ls-files", "-sv") != staged {
					t.Fatalf("expected refusal with unchanged index, got %v, %s", err, out("ls-files", "-sv"))
				}
			}
			if out("rev-parse", "HEAD") != base || out("rev-parse", "keep") != base {
				t.Fatal("ref changed")
			}
			for name, want := range map[string]string{"tracked.txt": "later", "two": "new save"} {
				if b, err := os.ReadFile(filepath.Join(repo, name)); err != nil || string(b) != want {
					t.Fatalf("%s: %q, %v", name, b, err)
				}
			}
		})
	}
}

func TestReviewedIndexRecovery(t *testing.T) {
	for _, mode := range []string{"split", "unchanged", "restaged", "locked", "switched", "replaced lock", "changed lock", "paused", "moved index", "absent"} {
		t.Run(mode, func(t *testing.T) {
			repo, git := viewTestRepo(t)
			out := func(args ...string) string { return strings.TrimSpace(string(readOut(t, repo, args...))) }
			base := out("rev-parse", "HEAD")
			index := filepath.Join(repo, ".git", "index")
			lock := index + ".lock"
			write := func(path, data string) {
				t.Helper()
				if err := os.WriteFile(path, []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			write(filepath.Join(repo, "one"), "candidate")
			git("add", "one")
			u := ReviewedIndexUpdate{Before: base, After: out("write-tree")}
			git("read-tree", base)
			if mode == "split" {
				git("update-index", "--skip-worktree", "tracked.txt")
				git("update-index", "--split-index")
			}
			if mode == "absent" {
				if err := os.Remove(index); err != nil {
					t.Fatal(err)
				}
			}
			shared := out("rev-parse", "--shared-index-path")
			if mode == "split" && shared == "" {
				t.Fatal("expected a split index")
			}
			version, err := IndexGeneration(t.Context(), repo)
			if err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "restaged":
				git("read-tree", u.After)
				git("read-tree", base)
			case "locked":
				write(lock, "other")
			}
			prior := out("ls-files", "-sv")
			err = u.Apply(t.Context(), repo, version, func() bool {
				if _, err := os.Lstat(lock); err != nil {
					t.Fatal("missing index lock")
				}
				switch mode {
				case "paused":
					write(filepath.Join(repo, ".git", "MERGE_HEAD"), base+"\n")
				case "moved index":
					data, err := os.ReadFile(index)
					if err != nil {
						t.Fatal(err)
					}
					write(index+".other", string(data))
					if err := os.Rename(index+".other", index); err != nil {
						t.Fatal(err)
					}
				case "changed lock":
					write(lock, "stray write")
				case "replaced lock":
					if err := os.Rename(lock, lock+".old"); err != nil {
						t.Fatal(err)
					}
					write(lock, "other")
				}
				return mode != "switched"
			})
			if mode == "locked" || mode == "replaced lock" {
				if data, err := os.ReadFile(lock); err != nil || string(data) != "other" {
					t.Fatalf("foreign lock lost: %q %v", data, err)
				}
			} else if _, err := os.Lstat(lock); !os.IsNotExist(err) {
				t.Fatalf("index lock leaked: %v", err)
			}
			if got := out("rev-parse", "--shared-index-path"); got != shared {
				t.Fatalf("split base changed from %q to %q", shared, got)
			}
			if mode == "split" || mode == "unchanged" || mode == "absent" {
				if err != nil || out("show", ":one") != "candidate" || out("ls-files", "-sv", "tracked.txt") != prior {
					t.Fatalf("unexpected result %v, index %q, prior %q", err, out("ls-files", "-sv"), prior)
				}
			} else if err == nil || out("ls-files", "-sv") != prior {
				t.Fatalf("expected refusal and unchanged staging, got %v", err)
			}
		})
	}
}

func TestPrivateIndexTree(t *testing.T) {
	for _, mode := range []string{"partial", "split", "intent", "unmerged"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			repo, git := viewTestRepo(t)
			out := func(args ...string) string { return strings.TrimSpace(string(readOut(t, repo, args...))) }
			write := func(name, data string) {
				if err := os.WriteFile(filepath.Join(repo, name), []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			base := out("rev-parse", "HEAD")
			write("tracked.txt", "partial")
			write("staged", "new")
			git("add", "tracked.txt", "staged")
			write("tracked.txt", "other hunk")
			switch mode {
			case "split":
				git("update-index", "--split-index")
			case "intent":
				write("new", "unstaged")
				git("add", "-N", "new")
			case "unmerged":
				cmd := exec.Command("git", "update-index", "--index-info")
				cmd.Dir = repo
				cmd.Stdin = strings.NewReader("0 " + strings.Repeat("0", len(base)) + "\ttracked.txt\n100644 " + out("rev-parse", ":tracked.txt") + " 2\ttracked.txt\n")
				if err := cmd.Run(); err != nil {
					t.Fatal(err)
				}
			}
			before, err := IndexGeneration(ctx, repo)
			if err != nil {
				t.Fatal(err)
			}
			tree, captureErr := PrivateIndexTree(ctx, repo)
			after, err := IndexGeneration(ctx, repo)
			if err != nil || before != after || out("rev-parse", "HEAD") != base {
				t.Fatal("mutated source staging or history")
			}
			if mode == "intent" || mode == "unmerged" {
				if captureErr == nil {
					t.Fatal("accepted incomplete index")
				}
				return
			}
			if captureErr != nil {
				t.Fatal(captureErr)
			}
			if out("show", tree+":tracked.txt") != "partial" || out("show", tree+":staged") != "new" {
				t.Fatal("incorrect staged snapshot")
			}
			host, _ := viewTestRepo(t)
			if err := ImportIsolatedObjects(ctx, repo, host, tree); err != nil {
				t.Fatal(err)
			}
			if data, err := ObserveGit(ctx, host, "show", tree+":staged"); err != nil || string(data) != "new" {
				t.Fatalf("staged blob: %q %v", data, err)
			}
		})
	}
}

func TestCapturePrivateIndexRejectsChangeDuringVisit(t *testing.T) {
	repo, git := viewTestRepo(t)
	git("update-index", "--skip-worktree", "tracked.txt")
	var visited string
	_, err := CapturePrivateIndex(t.Context(), repo, func(name string) error {
		visited = name
		git("update-index", "--no-skip-worktree", "tracked.txt")
		return nil
	})
	if visited != "tracked.txt" || err == nil || !strings.Contains(err.Error(), "staging changed") {
		t.Fatalf("visited %q, capture returned %v", visited, err)
	}
}
