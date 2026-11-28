package box

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// scanFixture is a mount source shaped like a workspace where Git is at work: an object that has
// its temporary name too, as between Git's hard link and its unlink.
func scanFixture(t *testing.T) (source, object, temporary string) {
	t.Helper()
	source, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	objects := filepath.Join(source, ".git", "objects", "4f")
	if err := os.MkdirAll(objects, 0o700); err != nil {
		t.Fatal(err)
	}
	object, temporary = filepath.Join(objects, "63ea129f3bdda4404c3ad93f419a37929809c5"), filepath.Join(objects, "tmp_obj_hO7fRn")
	if err := os.WriteFile(temporary, []byte("object"), 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(temporary, object); err != nil {
		t.Fatal(err)
	}
	return source, object, temporary
}

// A box that starts on an isolated fork scans what it mounts. Another box may be committing there:
// Git gives a new object its name by hard link and removes the temporary name after, and removes
// its lock files. A scan that meets either looks again and finds the fork as it is.
func TestIsolatedLaunchScanLooksAgainAtWhatGitIsChanging(t *testing.T) {
	t.Run("an object with its temporary name", func(t *testing.T) {
		source, _, temporary := scanFixture(t)
		passes := 0
		err := scanIsolatedControlSource(source, nil, func(root string, visit fs.WalkDirFunc) error {
			passes++
			if passes == 2 { // Git has removed the temporary name by now
				if err := os.Remove(temporary); err != nil {
					t.Fatal(err)
				}
			}
			return filepath.WalkDir(root, visit)
		})
		if err != nil || passes != 2 {
			t.Fatalf("passes=%d, %v; want the mount accepted on the second", passes, err)
		}
	})
	t.Run("a lock removed after it was listed", func(t *testing.T) {
		source, _, temporary := scanFixture(t)
		if err := os.Remove(temporary); err != nil {
			t.Fatal(err)
		}
		lock := filepath.Join(source, ".git", "index.lock")
		if err := os.WriteFile(lock, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		passes := 0
		err := scanIsolatedControlSource(source, nil, func(root string, visit fs.WalkDirFunc) error {
			passes++
			return filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
				if path == lock && err == nil {
					if err := os.Remove(lock); err != nil {
						t.Fatal(err)
					}
				}
				return visit(path, entry, err)
			})
		})
		if err != nil || passes != 2 {
			t.Fatalf("passes=%d, %v; want the mount accepted on the second", passes, err)
		}
	})
	t.Run("a folder removed after it was listed", func(t *testing.T) {
		source, _, temporary := scanFixture(t)
		if err := os.Remove(temporary); err != nil {
			t.Fatal(err)
		}
		emptied := filepath.Join(source, ".git", "objects", "1b")
		passes := 0
		err := scanIsolatedControlSource(source, nil, func(root string, visit fs.WalkDirFunc) error {
			passes++
			if passes == 1 { // what WalkDir reports when it cannot read a folder it listed
				return visit(emptied, nil, &fs.PathError{Op: "open", Path: emptied, Err: fs.ErrNotExist})
			}
			return filepath.WalkDir(root, visit)
		})
		if err != nil || passes != 2 {
			t.Fatalf("passes=%d, %v; want the mount accepted on the second", passes, err)
		}
	})
}

// What the scan exists to refuse stays refused: a shared inode that every pass meets, by name, and
// host IPC at once, also when it turns up only on a later pass.
func TestIsolatedLaunchScanStillRefusesWhatStays(t *testing.T) {
	t.Run("a second name that stays", func(t *testing.T) {
		source, object, _ := scanFixture(t)
		passes := 0
		err := scanIsolatedControlSource(source, nil, func(root string, visit fs.WalkDirFunc) error {
			passes++
			return filepath.WalkDir(root, visit)
		})
		if err == nil || !strings.Contains(err.Error(), "contains a shared file inode at") || passes != 3 {
			t.Fatalf("passes=%d, %v; want it refused after three", passes, err)
		}
		if !strings.Contains(err.Error(), filepath.Dir(object)) {
			t.Fatalf("the refusal does not name the file: %v", err)
		}
	})
	t.Run("a pipe that appears before the second pass", func(t *testing.T) {
		source, _, temporary := scanFixture(t)
		passes := 0
		err := scanIsolatedControlSource(source, nil, func(root string, visit fs.WalkDirFunc) error {
			passes++
			walked := filepath.WalkDir(root, visit)
			if passes == 1 {
				if err := os.Remove(temporary); err != nil {
					t.Fatal(err)
				}
				if err := syscall.Mkfifo(filepath.Join(source, "pipe"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			return walked
		})
		if err == nil || errors.As(err, new(isolatedSourceChanged)) || !strings.Contains(err.Error(), "contains host IPC or a device") || passes != 2 {
			t.Fatalf("passes=%d, %v; want the pipe refused on the second pass, at once", passes, err)
		}
	})
	t.Run("a source that does not exist", func(t *testing.T) {
		passes := 0
		err := scanIsolatedControlSource(filepath.Join(t.TempDir(), "missing"), nil, func(root string, visit fs.WalkDirFunc) error {
			passes++
			return filepath.WalkDir(root, visit)
		})
		if err == nil || passes > 1 {
			t.Fatalf("passes=%d, %v; want a missing source refused without another look", passes, err)
		}
	})
}
