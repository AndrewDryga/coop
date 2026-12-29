package forkspace

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"testing"

	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

func TestIgnoredPaths(t *testing.T) {
	repo, git := gitrepo.New(t)
	for name, body := range map[string]string{".gitignore": "build/\n*.log\n", "kept.log": "tracked", "a.log": "", "build/x": "", "src/:(top)y": ""} {
		at := filepath.Join(repo, name)
		if err := os.MkdirAll(filepath.Dir(at), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(at, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git("add", ".gitignore")
	git("add", "-f", "kept.log")
	got, err := IgnoredPaths(t.Context(), repo, []string{"a.log", "kept.log", "build/x", "src/:(top)y", ":(top)z", "gone/later.log"})
	if err != nil || !maps.Equal(got, map[string]bool{"a.log": true, "build/x": true, "gone/later.log": true}) {
		t.Fatalf("%v %v", got, err)
	}
	if got, err = IgnoredPaths(t.Context(), repo, []string{"src/new"}); err != nil || got["src/new"] {
		t.Fatalf("%v %v", got, err)
	}
}

// A folder with a tracked file is never ignored, in any letter case and with
// the file gone from the disk, whichever folders are asked about with it.
func TestIgnoredFolders(t *testing.T) {
	repo, git := gitrepo.New(t)
	write := func(name, body string) {
		t.Helper()
		path := filepath.Join(repo, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(".gitignore", "[Dd]at*/\n")
	write("Datz/kept", "x")
	git("add", "-f", ".gitignore", "Datz/kept")
	git("commit", "-q", "-m", "data")
	if err := os.RemoveAll(filepath.Join(repo, "Datz")); err != nil {
		t.Fatal(err)
	}
	names, want := []string{"datz", "src"}, map[string]bool{}
	for _, name := range []string{"src", "datz"} {
		if err := os.Mkdir(filepath.Join(repo, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 205 {
		name := fmt.Sprintf("data-%03d[a]", i)
		write(name+"/db", "x")
		names, want[name] = append(names, name), true
	}
	got, err := IgnoredFolders(t.Context(), repo, names)
	if err != nil || !maps.Equal(got, want) {
		t.Errorf("ignored folders = %d (datz %v, src %v), %v; want the %d others", len(got), got["datz"], got["src"], err, len(want))
	}
	if got, err := IgnoredFolders(t.Context(), repo, names[2:52]); err != nil || len(got) != 50 {
		t.Errorf("50 folders with no tracked file: %d, %v", len(got), err)
	}
	if got, err := IgnoredFolders(t.Context(), repo, []string{"src"}); err != nil || len(got) != 0 {
		t.Errorf("no ignored folder: %v, %v", got, err)
	}
}
