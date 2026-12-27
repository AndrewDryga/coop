package forkspace

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPackEditorHistory(t *testing.T) {
	repo := committedSetupRepo(t)
	packs := func() []string {
		files, err := filepath.Glob(filepath.Join(repo, ".git", "objects", "pack", "*.pack"))
		if err != nil {
			t.Fatal(err)
		}
		return files
	}
	run := func(n int) {
		t.Helper()
		if err := PackEditorHistory(t.Context(), repo); err != nil {
			t.Fatal(err)
		}
		if len(packs()) != n {
			t.Fatalf("expected %d packs, got %v", n, packs())
		}
	}
	run(0)
	for i := range 1024 {
		name := fmt.Sprintf("item-%d", i)
		if err := os.WriteFile(filepath.Join(repo, name), []byte(name), 0600); err != nil {
			t.Fatal(err)
		}
	}
	gitIn(t, repo, "add", ".")
	gitIn(t, repo, "-c", "gc.auto=0", "commit", "-qm", "many")
	head := GitOut(repo, "rev-parse", "HEAD")
	gitIn(t, repo, "rm", "--cached", "item-1")
	before := GitOut(repo, "write-tree")
	run(1)
	run(1)
	if GitOut(repo, "rev-parse", "HEAD") != head || GitOut(repo, "write-tree") != before {
		t.Fatal("maintenance changed project refs or staging")
	}
	gitIn(t, repo, "index-pack", "--verify", packs()[0])
	if _, err := os.Stat(filepath.Join(repo, ".git", "objects", head[:2], head[2:])); err != nil {
		t.Fatal("loose history was removed", err)
	}
	// A later batch adds no copies of objects from the first pack.
	for i := range 1024 {
		name := fmt.Sprintf("new-%d", i)
		if err := os.WriteFile(filepath.Join(repo, name), []byte(name), 0600); err != nil {
			t.Fatal(err)
		}
	}
	gitIn(t, repo, "add", ".")
	gitIn(t, repo, "-c", "gc.auto=0", "commit", "-qm", "another batch")
	run(2)
	copies := 0
	for _, pack := range packs() {
		if strings.Contains(string(readOut(t, repo, "verify-pack", "-v", pack)), head) {
			copies++
		}
	}
	if copies != 1 {
		t.Fatalf("original commit appears in %d packs", copies)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := PackEditorHistory(ctx, repo); err == nil {
		t.Fatal("accepted canceled maintenance")
	}
}
