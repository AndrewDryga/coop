package cli

import (
	"io/fs"
	"path/filepath"
	"testing"
)

// A folder inside the project may have a name that starts with two dots. It is still inside.
func TestPathsInAFolderWithTwoLeadingDotsStayInside(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	repo := filepath.Join(home, "..work")
	file := filepath.Join(repo, "..cache", "a.yaml")
	if got, want := tildeify(file), "~/..work/..cache/a.yaml"; got != want {
		t.Errorf("tildeify = %q, want %q", got, want)
	}
	if got, want := presetDisplayPath(repo, file), "..cache/a.yaml"; got != want {
		t.Errorf("presetDisplayPath = %q, want %q", got, want)
	}
	if _, global := presetPaths(repo, filepath.Dir(file)); global {
		t.Error("presetPaths calls a folder in the project global")
	}
	err := &fs.PathError{Op: "open", Path: file, Err: fs.ErrPermission}
	if got, want := pathReason(repo, "read", err), "Could not read ..cache/a.yaml: permission denied."; got != want {
		t.Errorf("pathReason = %q, want %q", got, want)
	}
	outside := filepath.Join(home, "other", "a.yaml")
	if got, want := presetDisplayPath(repo, outside), "~/other/a.yaml"; got != want {
		t.Errorf("presetDisplayPath outside the project = %q, want %q", got, want)
	}
}
