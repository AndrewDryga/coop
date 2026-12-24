package forkspace

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

// HooksFolder is core.hooksPath as a folder inside the repository: the repository's own setting
// before the person's global one, and nothing for a folder outside the repository.
func TestHooksFolder(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "global"))
	repo := initRepo(t)
	if got := HooksFolder(repo); got != "" {
		t.Fatalf("HooksFolder = %q with the setting unset, want none", got)
	}
	gitIn(t, repo, "config", "--global", "core.hooksPath", "shared/hooks")
	if got := HooksFolder(repo); got != "shared/hooks" {
		t.Errorf("HooksFolder = %q, want the global setting's folder", got)
	}
	for value, want := range map[string]string{
		".githooks":                         ".githooks",
		"./tools//hooks/":                   "tools/hooks",
		filepath.Join(repo, ".husky", "_"):  ".husky/_",
		"../elsewhere":                      "",
		".":                                 "",
		filepath.Join(t.TempDir(), "hooks"): "",
	} {
		gitIn(t, repo, "config", "core.hooksPath", value)
		if got := HooksFolder(repo); got != want {
			t.Errorf("core.hooksPath=%q: HooksFolder = %q, want %q", value, got, want)
		}
	}
	// An include is not followed: the repository's config is read as its own bytes alone.
	gitIn(t, repo, "config", "--unset", "core.hooksPath")
	gitIn(t, repo, "config", "--global", "--unset", "core.hooksPath")
	included := filepath.Join(repo, "included.config")
	if err := os.WriteFile(included, []byte("[core]\n\thooksPath = planted\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "config", "include.path", included)
	if got := HooksFolder(repo); got != "" {
		t.Errorf("HooksFolder = %q from an included file, want none", got)
	}
	if got := HooksFolder(filepath.Join(t.TempDir(), "no-repository")); got != "" {
		t.Errorf("HooksFolder = %q outside a repository, want none", got)
	}
}

// BlobAt reads one file as one revision holds it, and refuses what is missing or over the limit.
func TestBlobAt(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "global"))
	repo := initRepo(t)
	gitIn(t, repo, "config", "user.email", "t@t")
	gitIn(t, repo, "config", "user.name", "t")
	write := func(body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(repo, "web"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, "web", "package.json"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		gitIn(t, repo, "add", "-A")
		gitIn(t, repo, "commit", "-qm", "change")
	}
	write("first\n")
	write("second\n\n")
	if data, ok := BlobAt(repo, "HEAD~1", "web/package.json", 64); !ok || string(data) != "first\n" {
		t.Errorf("BlobAt(HEAD~1) = (%q, %v), want the first copy", data, ok)
	}
	if data, ok := BlobAt(repo, "HEAD", "web/package.json", 64); !ok || string(data) != "second\n\n" {
		t.Errorf("BlobAt(HEAD) = (%q, %v), want the second copy with its exact bytes", data, ok)
	}
	if _, ok := BlobAt(repo, "HEAD", "web/package.json", 3); ok {
		t.Error("BlobAt read a file over its limit")
	}
	if _, ok := BlobAt(repo, "HEAD", "web/missing.json", 64); ok {
		t.Error("BlobAt read a file the revision does not hold")
	}
}

func TestGitInputTracked(t *testing.T) {
	repo, git := gitrepo.NewCommitted(t)
	write := func(name string) {
		file := filepath.Join(repo, name)
		if err := os.MkdirAll(filepath.Dir(file), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte("tracked"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	write("incoming")
	write("folder/tracked")
	git("add", "incoming", "folder")
	git("commit", "-qm", "first layout")
	git("rm", "-q", "incoming")
	git("commit", "-qm", "second layout")
	write("incoming/sibling")
	write("staged")
	git("add", "incoming", "staged")
	for name, want := range map[string]bool{
		"incoming/missing":     true,
		"STAGED/missing/rules": true,
		"folder/tracked":       true,
		"folder/private":       false,
		"folder/new/rules":     false,
	} {
		if got, err := GitInputTracked(t.Context(), repo, name, true); err != nil || got != want {
			t.Errorf("GitInputTracked(%q) = %t, %v, want %t", name, got, err, want)
		}
	}
}
