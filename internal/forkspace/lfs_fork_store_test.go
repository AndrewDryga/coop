package forkspace

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

// A box writes its fork's .git, so nothing there may lead co:op to another store. Git refuses such a
// fork too, but a running box can plant the file between that check and the read.
func TestForkLFSStoreIsOnlyItsOwnGitFolder(t *testing.T) {
	project, _ := gitrepo.NewCommitted(t)
	payload := []byte("the project's")
	pointer := LFSPointer{OID: fmt.Sprintf("%x", sha256.Sum256(payload)), Size: int64(len(payload))}
	object := filepath.Join(project, lfsObjectPath(pointer.OID))
	if err := os.MkdirAll(filepath.Dir(object), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(object, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, plant := range map[string]func(git string) error{
		"commondir": func(git string) error {
			if err := os.Mkdir(git, 0o755); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(git, "commondir"), []byte(filepath.Join(project, ".git")+"\n"), 0o644)
		},
		"gitdir": func(git string) error {
			return os.WriteFile(git, []byte("gitdir: "+filepath.Join(project, ".git")+"\n"), 0o644)
		},
		"symlink": func(git string) error { return os.Symlink(filepath.Join(project, ".git"), git) },
		"lfs symlink": func(git string) error {
			if err := os.Mkdir(git, 0o755); err != nil {
				return err
			}
			return os.Symlink(filepath.Join(project, ".git", "lfs"), filepath.Join(git, "lfs"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			fork := t.TempDir()
			if err := plant(filepath.Join(fork, ".git")); err != nil {
				t.Fatal(err)
			}
			stores, err := openForkLFSStores(fork)
			if (err != nil) != (name == "gitdir" || name == "symlink") {
				t.Errorf("open = %v", err)
			}
			defer closeLFSStores(stores)
			if _, ok := lfsStoreWith(t.Context(), stores, pointer); ok {
				t.Error("the fork's store gives a payload of the project")
			}
		})
	}
}

func lfsTestPointer(payload string) LFSPointer {
	oid := fmt.Sprintf("%x", sha256.Sum256([]byte(payload)))
	return LFSPointer{OID: oid, Size: int64(len(payload)),
		data: fmt.Appendf(nil, "version https://git-lfs.github.com/spec/v1\noid sha256:%s\nsize %d\n", oid, len(payload))}
}
