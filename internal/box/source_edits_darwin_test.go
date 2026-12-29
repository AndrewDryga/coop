package box

import (
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestSourceWatchRetriesBlockedFolderOnMac(t *testing.T) {
	chmod := func(args ...string) error {
		out, err := exec.Command("chmod", args...).CombinedOutput()
		if err != nil {
			return fmt.Errorf("chmod %v: %w\n%s", args, err, out)
		}
		return nil
	}
	blocks := make(map[string][2]func(string) error)
	for name, at := range map[string]string{"immutable parent": "", "immutable folder": "kept"} {
		blocks[name] = [2]func(string) error{
			func(top string) error { return unix.Chflags(filepath.Join(top, at), unix.UF_IMMUTABLE) },
			func(top string) error { return unix.Chflags(filepath.Join(top, at), 0) },
		}
	}
	blocks["access list"] = [2]func(string) error{
		func(top string) error {
			return errors.Join(chmod("+a", "everyone deny delete", filepath.Join(top, "kept")), chmod("+a", "everyone deny delete_child", top))
		},
		func(top string) error { return chmod("-RN", top) },
	}
	checkBlockedFolders(t, blocks)
}
