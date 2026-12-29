package tasks

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRetainedReferences(t *testing.T) {
	t.Setenv(TestLeaseAuthorityRootEnv, t.TempDir())
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	other := t.TempDir()
	const key = "1320123456789abc1320123456789abc"
	const run = "1020123456789abc"
	for path, body := range map[string]string{
		filepath.Join(repo, "prior", StateDone, "earlier"):        key,
		filepath.Join(other, "current", StateBacklog, "proposal"): run,
	} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(path, "task.md"), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	root := filepath.Join(repo, "prior")
	dir, err := OpenLeaseAuthorityRoot()
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	writeLeaseIdentity(dir, leaseKeyOf(root, "earlier"), root, "earlier")
	refs, err := RetainedReferences(t.Context(), []string{repo, other}, []string{"current"})
	if err != nil || !refs[key] || !refs[run] || !refs["proposal"] || !refs["earlier"] {
		t.Fatalf("retained %v: %v", refs, err)
	}
	if err := os.Symlink(root, filepath.Join(other, "linked")); err != nil {
		t.Fatal(err)
	}
	if _, err := RetainedReferences(t.Context(), []string{other}, []string{"linked"}); err == nil {
		t.Fatal("accepted a linked queue")
	}
}
