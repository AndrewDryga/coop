package runfiles

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRescueDrafts(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := root.Mkdir("launch", 0700); err != nil {
		t.Fatal(err)
	}
	if err := root.Symlink("launch", "alias"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".", "..", "alias", "alias/nested", "launch/.."} {
		if err := RescueDrafts(root, name); err == nil {
			t.Fatalf("accepted %s", name)
		}
	}
	for _, kind := range []string{"skills", "commands", "roles", "rules", "settings", "hooks", "task"} {
		leaf := DraftPrefix(kind, "claude") + "123"
		src := filepath.Join("launch", leaf)
		if err := root.Mkdir(src, 0755); err != nil {
			t.Fatal(err)
		}
		if err := root.Symlink("unresolved", filepath.Join(src, "link")); err != nil {
			t.Fatal(err)
		}
		old := "personal-recovery-" + leaf
		if kind == "task" {
			old = "task-recovery-" + leaf
		}
		if err := root.Mkdir(old, 0700); err != nil {
			t.Fatal(err)
		}
		if err := RescueDrafts(root, "launch"); err != nil {
			t.Fatal(err)
		}
		if err := RescueDrafts(root, "launch"); err != nil {
			t.Fatal(err)
		}
		if entries, err := os.ReadDir(filepath.Join(dir, old)); err != nil || len(entries) != 0 {
			t.Fatal("changed prior recovery")
		}
		matches, err := filepath.Glob(filepath.Join(dir, old+"-*"))
		if err != nil || len(matches) != 1 {
			t.Fatalf("fresh directory: %v %v", matches, err)
		}
		old = filepath.Base(matches[0])
		if st, err := root.Stat(old); err != nil || st.Mode().Perm() != 0700 {
			t.Fatalf("recovery folder permissions: %v %v", st, err)
		}
		if got, err := root.Readlink(filepath.Join(old, "draft/link")); err != nil || got != "unresolved" {
			t.Fatalf("opaque content %q: %v", got, err)
		}
	}
}
