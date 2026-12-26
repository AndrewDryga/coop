package forkspace

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestObserveSplitIndex(t *testing.T) {
	for _, mode := range []string{"v2", "v3", "v4", "linked", "sha256"} {
		t.Run(mode, func(t *testing.T) {
			if mode == "sha256" {
				t.Setenv("GIT_DEFAULT_HASH", "sha256")
			}
			repo, git := viewTestRepo(t)
			if mode == "linked" {
				base, err := filepath.EvalSymlinks(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				repo = filepath.Join(base, "work")
				git("worktree", "add", "--detach", repo, "HEAD")
			}
			run := func(args ...string) []byte { return readOut(t, repo, args...) }
			write := func(rel, data string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(repo, rel), []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			write("tracked.txt", "staged\n")
			write("link", "a\n")
			write("link2", "b\n")
			run("add", "tracked.txt", "link", "link2")
			if mode == "v3" {
				run("update-index", "--skip-worktree", "link2")
			}
			if strings.HasPrefix(mode, "v") {
				run("update-index", "--index-version", mode[1:])
			}
			run("update-index", "--split-index")
			write("tracked.txt", "working\n")
			write("links", "later\n")
			run("add", "links")
			if mode == "v3" {
				// Git can move all flagged entries into the shared base and
				// write an empty v2 delta, depending on the file timestamps.
				// Keep an extended entry in the delta as well as in the base.
				run("-c", "splitIndex.maxPercentChange=100", "update-index", "--skip-worktree", "links")
			}
			want := run("ls-files", "-v", "--stage", "-z")
			index := strings.TrimSpace(string(run("rev-parse", "--absolute-git-dir")))
			shared := strings.TrimSpace(string(run("rev-parse", "--shared-index-path")))
			if !filepath.IsAbs(shared) {
				shared = filepath.Join(repo, shared)
			}
			if !strings.HasPrefix(filepath.Base(shared), "sharedindex.") {
				t.Fatal("fixture does not have a split index")
			}
			old := time.Now().Add(-time.Hour).Truncate(time.Second)
			if err := os.Chtimes(shared, old, old); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(filepath.Join(index, "index"))
			if err != nil {
				t.Fatal(err)
			}
			if strings.HasPrefix(mode, "v") && (len(before) < 12 || int(before[7]) != int(mode[1]-'0')) {
				t.Fatalf("unexpected index header for %s: %x", mode, before[:min(len(before), 12)])
			}
			if mode == "sha256" && len(filepath.Base(shared)) != len("sharedindex.")+64 {
				t.Fatalf("expected sha256, got %s", shared)
			}
			got, err := ObserveGit(t.Context(), repo, "ls-files", "-v", "--stage", "-z")
			if err != nil || !bytes.Equal(want, got) {
				t.Fatalf("observed staging %q, want %q: %v", got, want, err)
			}
			digest, err := ObserveReviewBase(t.Context(), repo, []string{"tracked.txt"}, nil, false)
			if err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(shared)
			if err != nil || !info.ModTime().Equal(old) {
				t.Fatalf("real shared index touched: %+v %v", info, err)
			}
			if after, err := os.ReadFile(filepath.Join(index, "index")); err != nil || !bytes.Equal(after, before) {
				t.Fatal("observation changed the index")
			}
			run("update-index", "--no-split-index")
			same, err := ObserveReviewBase(t.Context(), repo, []string{"tracked.txt"}, nil, false)
			if err != nil || same != digest {
				t.Fatalf("storage format changed the review: %v", err)
			}
			run("add", "tracked.txt")
			run("update-index", "--split-index")
			next, err := ObserveReviewBase(t.Context(), repo, []string{"tracked.txt"}, nil, false)
			if err != nil || next == digest {
				t.Fatalf("missed staged edit: %v", err)
			}
		})
	}
}

func TestObserveSplitIndexKeepsIndexFlagsAndStages(t *testing.T) {
	repo, git := viewTestRepo(t)
	git("update-index", "--split-index")
	git("update-index", "--assume-unchanged", "tracked.txt")
	if err := os.WriteFile(filepath.Join(repo, "pending"), []byte("next"), 0600); err != nil {
		t.Fatal(err)
	}
	git("add", "--intent-to-add", "pending")
	for _, args := range [][]string{{"ls-files", "-v", "--stage", "-z"}, {"status", "--porcelain=v2", "-z"}} {
		want := readOut(t, repo, args...)
		got, err := ObserveGit(t.Context(), repo, args...)
		if err != nil || !bytes.Equal(want, got) {
			t.Fatalf("flags %v: %q, want %q: %v", args, got, want, err)
		}
	}
}

func TestObserveSplitIndexNeedsOnlyTheSelectedBase(t *testing.T) {
	for _, kind := range []string{"unrelated", "missing", "oversize", "fifo", "device"} {
		t.Run(kind, func(t *testing.T) {
			repo, git := viewTestRepo(t)
			git("update-index", "--split-index")
			name := strings.TrimSpace(string(readOut(t, repo, "rev-parse", "--shared-index-path")))
			if !filepath.IsAbs(name) {
				name = filepath.Join(repo, name)
			}
			if !strings.HasPrefix(filepath.Base(name), "sharedindex.") {
				t.Fatal("expected split index")
			}
			switch kind {
			case "missing":
				if err := os.Remove(name); err != nil {
					t.Fatal(err)
				}
			case "unrelated":
				plantMetadata(t, filepath.Join(filepath.Dir(name), "sharedindex."+strings.Repeat("a", 40)), "oversize", gitStoreFileLimit)
			default:
				plantMetadata(t, name, kind, gitStoreFileLimit)
			}
			err := returnsWithin(t, "observing a split index", func() error {
				_, err := ObserveGit(t.Context(), repo, "ls-files", "-v", "--stage", "-z")
				return err
			})
			if kind == "unrelated" {
				if _, e := GitCommand(t.Context(), repo, "ls-files"); e != nil {
					t.Fatalf("inactive base: %v", e)
				}
			} else if kind != "missing" {
				if _, e := GitCommand(t.Context(), repo, "ls-files"); e == nil {
					t.Fatal("live index accepted invalid shared base")
				}
			}
			if (err == nil) != (kind == "unrelated") {
				t.Fatalf("%s: %v", kind, err)
			}
		})
	}
}
