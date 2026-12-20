package forkspace

import (
	"os"
	"path/filepath"
	"testing"
)

// A box that can write the folder holding a project's forks folder can replace it with a link.
// Removing a fork then refuses, rather than deleting a same-named folder wherever the link leads.
func TestDestroyRefusesALinkedForksFolder(t *testing.T) {
	parent := t.TempDir()
	elsewhere := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.MkdirAll(filepath.Join(elsewhere, "perf"), 0o700); err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(parent, "project")
	if err := os.Symlink(elsewhere, Home(repo)); err != nil {
		t.Fatal(err)
	}
	if err := Destroy(repo, "perf", pinnedWorkspace(t, repo, "perf")); err == nil {
		t.Fatal("Destroy removed a fork through a linked forks folder")
	}
	if _, err := os.Stat(filepath.Join(elsewhere, "perf")); err != nil {
		t.Fatalf("a folder the link led to was removed: %v", err)
	}
}
