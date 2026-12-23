package gitrepo

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestCommittedSeedCopiesHaveIndependentObjectsAndAuthority(t *testing.T) {
	a, runA := NewCommitted(t)
	b, runB := NewCommitted(t)
	head := func(repo string) string {
		t.Helper()
		cmd := exec.Command("git", "rev-parse", "HEAD")
		cmd.Dir = repo
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(out))
	}
	original := head(a)
	if head(b) != original {
		t.Fatal("seed copies have different bases")
	}
	if err := filepath.WalkDir(filepath.Join(a, ".git"), func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(a, path)
		if err != nil {
			return err
		}
		left, err := os.Lstat(path)
		if err != nil {
			return err
		}
		right, err := os.Lstat(filepath.Join(b, rel))
		if err != nil {
			return err
		}
		if !left.Mode().IsRegular() || !right.Mode().IsRegular() || os.SameFile(left, right) {
			t.Fatalf("shared/link seed file %s", rel)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"objects/info/alternates", "commondir"} {
		if _, err := os.Lstat(filepath.Join(b, ".git", name)); !os.IsNotExist(err) {
			t.Fatalf("shared authority %s: %v", name, err)
		}
	}
	runA("config", "user.name", "Changed")
	runA("commit", "-q", "--allow-empty", "-m", "private change")
	worktree := filepath.Join(t.TempDir(), "linked")
	runA("worktree", "add", "-q", "--detach", worktree)
	if head(a) == original || head(b) != original {
		t.Fatal("commit crossed private copies")
	}
	if err := os.RemoveAll(filepath.Join(a, ".git")); err != nil {
		t.Fatal(err)
	}
	runB("fsck", "--full")
	c, _ := NewCommitted(t)
	if head(c) != original || head(b) != original {
		t.Fatal("mutating one copy changed the seed")
	}
	body, err := os.ReadFile(filepath.Join(c, ".git", "config"))
	if err != nil || strings.Contains(string(body), "Changed") {
		t.Fatalf("config crossed seed copies: %s, %v", body, err)
	}
}

// A fixture commit starts no git maintenance: since git 2.47 it runs in the background after the
// commit returns and takes .git/objects/maintenance.lock while the seed or a test reads the folder.
func TestFixtureCommitsStartNoMaintenance(t *testing.T) {
	trace := filepath.Join(t.TempDir(), "trace")
	t.Setenv("GIT_TRACE", trace)
	_, fresh := New(t)
	fresh("commit", "-q", "--allow-empty", "-m", "base")
	_, committed := NewCommitted(t)
	committed("commit", "-q", "--allow-empty", "-m", "next")
	data, err := os.ReadFile(trace)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "commit") {
		t.Fatalf("GIT_TRACE recorded no commit, so this check proves nothing:\n%s", data)
	}
	if strings.Contains(string(data), "maintenance") {
		t.Fatalf("a fixture commit started git maintenance:\n%s", data)
	}
}

// A test run that Git itself started, from a hook or `git bisect run`, inherits the variables that
// tie Git to the developer's repository. A fixture's commands must still work in the fixture.
func TestFixturesIgnoreAnInheritedRepository(t *testing.T) {
	other, _ := New(t)
	head := func() string {
		data, err := os.ReadFile(filepath.Join(other, ".git", "HEAD"))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	before := head()
	t.Setenv("GIT_DIR", filepath.Join(other, ".git"))
	t.Setenv("GIT_COMMON_DIR", filepath.Join(other, ".git"))
	t.Setenv("GIT_WORK_TREE", other)
	t.Setenv("GIT_INDEX_FILE", filepath.Join(other, ".git", "index"))
	for name, fixture := range map[string]func(*testing.T) (string, func(...string)){"New": New, "NewCommitted": NewCommitted} {
		repo, git := fixture(t)
		git("symbolic-ref", "HEAD", "refs/heads/fixture")
		git("commit", "-q", "--allow-empty", "-m", "in the fixture")
		if _, err := os.Stat(filepath.Join(repo, ".git", "refs", "heads", "fixture")); err != nil {
			t.Errorf("%s: the fixture's commit did not land in the fixture: %v", name, err)
		}
	}
	if after := head(); after != before {
		t.Fatalf("a fixture wrote the inherited repository: HEAD %q, was %q", after, before)
	}
}
