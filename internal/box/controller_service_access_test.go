package box

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

func TestOnlyPinnedReadOnlyInputsGainServiceReadAccess(t *testing.T) {
	ws, git := gitrepo.New(t)
	source := t.TempDir()
	put := func(dir, name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	put(source, "compose.yml", `services:
  db:
    image: postgres:17-alpine
    volumes:
      - ./startup:/init:ro
      - ./modified:/modified:ro
      - ./linked:/linked:ro
      - ./symlink:/symlink:ro
      - ./untracked:/untracked:ro
      - ./both:/readonly:ro
      - ./both:/writable:rw
  optin:
    image: postgres:17-alpine
    profiles: [optional]
    volumes:
      - ./optional:/optional:ro
`)
	put(ws, "compose.yml", "services: {db: {image: postgres, volumes: ['./other:/init:ro']}}")
	for _, name := range []string{"startup", "optional", "both", "modified", "linked", "other"} {
		put(ws, name, "data")
	}
	if err := os.Symlink("other", filepath.Join(ws, "symlink")); err != nil {
		t.Fatal(err)
	}
	git("add", ".")
	git("commit", "-qm", "fixture")
	put(ws, "untracked", "data")
	put(ws, "modified", "changed")
	if err := os.Link(filepath.Join(ws, "linked"), filepath.Join(ws, "extra")); err != nil {
		t.Fatal(err)
	}
	if err := PrepareControllerServiceFiles(t.Context(), source, ws, "compose.yml"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"startup", "optional", "both", "modified", "linked", "other", "untracked"} {
		info, err := os.Stat(filepath.Join(ws, name))
		if err != nil {
			t.Fatal(err)
		}
		want := os.FileMode(0600)
		if name == "startup" {
			want = 0644
		}
		if info.Mode().Perm() != want {
			t.Errorf("%s mode %v", name, info.Mode())
		}
	}
}
