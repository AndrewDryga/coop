// Package runfiles protects unfinished personal edits from launch cleanup.
package runfiles

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// DraftPrefix distinguishes writable personal copies from synthesized inputs.
// The parent of each copy is host-only. A guest can edit the contents, never
// the name that marks a copy for recovery.
func DraftPrefix(kind, provider string) string {
	return "coop-" + kind + "-" + provider + "-draft-"
}

// RescueDrafts runs only after a launch has no consumers. Successful saves
// already removed their copies. Move leftovers intact on the same filesystem,
// without opening anything supplied by the guest or importing it as settings.
// An uncertain location leaves cleanup pending for a safe retry.
func RescueDrafts(root *os.Root, dir string) error {
	if !filepath.IsLocal(dir) || dir == "." || filepath.Clean(dir) != dir {
		return os.ErrInvalid
	}
	prefix := ""
	for part := range strings.SplitSeq(dir, string(filepath.Separator)) {
		prefix = filepath.Join(prefix, part)
		info, err := root.Lstat(prefix)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("invalid launch folder %s", prefix)
		}
	}
	entries, err := fs.ReadDir(root.FS(), dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		kind, _, _ := strings.Cut(strings.TrimPrefix(name, "coop-"), "-")
		if !strings.HasPrefix(name, "coop-") || !strings.Contains(name, "-draft-") {
			continue
		}
		switch kind {
		case "roles", "skills", "rules", "commands", "settings", "hooks", "task":
		default:
			continue
		}
		if !entry.IsDir() {
			return fmt.Errorf("invalid launch draft %s", name)
		}
		// The directory is created exclusively and stays private even if the
		// workload changed the permissions of its copy.
		kept := "personal-recovery-" + name
		if kind == "task" {
			kept = "task-recovery-" + name
		}
		if err := root.Mkdir(kept, 0700); errors.Is(err, os.ErrExist) {
			// A crash can leave the first directory empty. Never reuse it.
			kept += "-" + rand.Text()
			if err := root.Mkdir(kept, 0700); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
		if err := root.Rename(filepath.Join(dir, name), filepath.Join(kept, "draft")); err != nil {
			_ = root.Remove(kept)
			return fmt.Errorf("retain personal files in %s: %w", kept, err)
		}
	}
	return nil
}
