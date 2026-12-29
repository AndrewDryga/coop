package forkspace

import (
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
