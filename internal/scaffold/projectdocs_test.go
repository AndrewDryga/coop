package scaffold

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
)

// A box can write these folders, so the lists are bounded, stay in the project and never wait on a FIFO,
// and a preview's copy lists the same files.
func TestProjectDocsIsBounded(t *testing.T) {
	repo, mirror := t.TempDir(), t.TempDir()
	outside := t.TempDir()
	write(t, outside, "secret.yml", "")
	for i := range maxProjectDocs + 5 {
		write(t, repo, fmt.Sprintf(".cursor/rules/%03d.mdc", i), "a rule")
	}
	write(t, repo, ".github/workflows/ci.yml", "on: push")
	for _, err := range []error{
		syscall.Mkfifo(filepath.Join(repo, "CONTRIBUTING.md"), 0o644),
		syscall.Mkfifo(filepath.Join(repo, ".gitlab-ci.yml"), 0o644),
		os.Symlink("..", filepath.Join(repo, ".github/workflows/loop")),
		os.Symlink(outside, filepath.Join(repo, ".github/workflows/outside")),
		os.Symlink(filepath.Join(outside, "secret.yml"), filepath.Join(repo, ".github/copilot-instructions.md")),
		os.Symlink(outside, filepath.Join(repo, ".circleci")),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := Mirror(repo, mirror); err != nil {
		t.Fatal(err)
	}
	for name, dir := range map[string]string{"project": repo, "copy": mirror} {
		guidance, ci := ProjectDocs(dir)
		if len(guidance) != maxProjectDocs || guidance[0] != ".cursor/rules/000.mdc" || !slices.Equal(ci, []string{".github/workflows/ci.yml"}) {
			t.Errorf("%s: %d guidance files %q, CI %q", name, len(guidance), guidance[:min(len(guidance), 2)], ci)
		}
	}
	if data, err := os.ReadFile(filepath.Join(mirror, ".cursor/rules/000.mdc")); err != nil || len(data) != 0 {
		t.Errorf("the copy holds %q, %v; only the name is needed", data, err)
	}
}

// A project can keep .github as a link to another of its folders, and the copy lists what is there too. A
// link that leads out of the project is not followed, on either side.
func TestMirrorKeepsProjectDocsBehindALink(t *testing.T) {
	repo, mirror, outside := t.TempDir(), t.TempDir(), t.TempDir()
	write(t, repo, "tools/ci/.host/workflows/ci.yml", "on: push")
	write(t, outside, "rules/a.mdc", "")
	for link, target := range map[string]string{".github": "tools/ci/.host", ".cursor": outside} {
		if err := os.Symlink(target, filepath.Join(repo, link)); err != nil {
			t.Fatal(err)
		}
	}
	if err := Mirror(repo, mirror); err != nil {
		t.Fatal(err)
	}
	for name, dir := range map[string]string{"project": repo, "copy": mirror} {
		if guidance, ci := ProjectDocs(dir); len(guidance) != 0 || !slices.Equal(ci, []string{".github/workflows/ci.yml"}) {
			t.Errorf("%s: guidance %q, CI %q", name, guidance, ci)
		}
	}
	if entries, err := os.ReadDir(outside); err != nil || len(entries) != 1 {
		t.Errorf("the copy wrote outside: %v (%v)", entries, err)
	}
}
