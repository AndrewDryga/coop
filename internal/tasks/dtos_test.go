package tasks

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A ticked subtask or a new decision moves the open tasks' stamp; a done task's files do not.
func TestOpenTaskStamps(t *testing.T) {
	root := t.TempDir()
	open := filepath.Join(root, StateInProgress, "one")
	done := filepath.Join(root, StateDone, "two")
	for _, dir := range []string{open, done} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "task.md"), []byte("- [ ] a\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	first := OpenTaskStamps([]string{root})
	if !strings.Contains(first, "one/task.md") || strings.Contains(first, "two/") {
		t.Fatalf("stamps = %q, want the open task only", first)
	}
	if err := os.WriteFile(filepath.Join(done, "task.md"), []byte("- [x] a, and more\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := OpenTaskStamps([]string{root}); got != first {
		t.Errorf("a done task's file moved the stamp")
	}
	if err := os.WriteFile(filepath.Join(open, "task.md"), []byte("- [x] a\n- [ ] b\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ticked := OpenTaskStamps([]string{root})
	if ticked == first {
		t.Errorf("a ticked subtask left the stamp unchanged")
	}
	if err := os.WriteFile(filepath.Join(open, "decision.md"), []byte("?\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	asked := OpenTaskStamps([]string{root})
	if asked == ticked {
		t.Errorf("a new decision left the stamp unchanged")
	}
	view := filepath.Join(open, "screenshots", "list")
	if err := os.MkdirAll(view, 0o755); err != nil {
		t.Fatal(err)
	}
	empty := OpenTaskStamps([]string{root})
	if err := os.WriteFile(filepath.Join(view, "v1.png"), []byte("png"), 0o644); err != nil {
		t.Fatal(err)
	}
	if empty == asked || OpenTaskStamps([]string{root}) == empty {
		t.Errorf("a new picture left the stamp unchanged")
	}
}
