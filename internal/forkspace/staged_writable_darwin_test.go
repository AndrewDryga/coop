package forkspace

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
)

// Writing out a second large working tree wore worker disks. APFS clonefile
// can clone a complete file under a smaller file-write limit. A Git checkout
// cannot, so this exercises the real fork path with a deterministic write bound.
func TestWritableStagedForkAvoidsRewritingUnchangedPayload(t *testing.T) {
	const limit = 256 << 10
	const fixture = "COOP_TEST_STAGED_WRITE_LIMIT_REPO"
	repo := os.Getenv(fixture)
	if repo == "" {
		repo = committedSetupRepo(t)
		file, err := os.Create(filepath.Join(repo, "payload"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := file.Write(bytes.Repeat([]byte("abcdefgh"), limit)); err != nil {
			t.Fatal(err)
		}
		if err := file.Close(); err != nil {
			t.Fatal(err)
		}
		file, err = os.Open(filepath.Join(repo, "payload"))
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		probe := filepath.Join(t.TempDir(), "probe")
		if err := cloneWritableFile(file, probe); errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.EXDEV) {
			t.Skip("filesystem does not support file clones")
		} else if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("* text=auto\n"), 0644); err != nil {
			t.Fatal(err)
		}
		gitIn(t, repo, "add", "payload", ".gitattributes")
		gitIn(t, repo, "commit", "-qm", "large compressible payload")
		child := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$")
		child.Env = append(os.Environ(), fixture+"="+repo)
		if out, err := child.CombinedOutput(); err != nil {
			t.Fatalf("create writable fork under write limit: %s: %v", out, err)
		}
		return
	}
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &syscall.Rlimit{Cur: limit, Max: limit}); err != nil {
		t.Fatal(err)
	}
	pin, err := gitOutputContext(t.Context(), repo, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	ws, err := SetupStagedWritableContext(t.Context(), repo, "writer", pin)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(ws, "payload"))
	if err != nil || !bytes.Equal(data, bytes.Repeat([]byte("abcdefgh"), limit)) {
		t.Fatalf("large pinned payload incomplete: got %d bytes: %v", len(data), err)
	}
}
