package forkspace

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"

	"github.com/AndrewDryga/coop/internal/safefile"
	"golang.org/x/sys/unix"
)

func privateObjectsKey(id Identity) string {
	return "generation-" + string(id.Generation) + ".private-objects"
}

// PrepareForkObjects runs before taking a writable filesystem snapshot. A
// generation may predate --no-hardlinks. Neither the project nor a disposable
// review checkout gets a migration record.
func PrepareForkObjects(workspace string) error {
	repo, id, err := ResolveProjectBinding(workspace)
	if err != nil || id == nil {
		return err
	}
	return prepareForkObjects(repo, *id, false)
}

// EnsurePrivateObjectsLocked is for launchers already holding LockState.
func EnsurePrivateObjectsLocked(repo string, id Identity) error {
	return prepareForkObjects(repo, id, true)
}

func prepareForkObjects(repo string, id Identity, locked bool) error {
	isolated, err := IsolatedGeneration(repo, id)
	if err != nil || isolated {
		return err
	}
	objects, err := openForkObjects(repo, id)
	if err != nil || objects == nil {
		return err
	}
	defer objects.Close()
	info, err := objects.Stat()
	if err != nil {
		return err
	}
	stat := info.Sys().(*syscall.Stat_t)
	want := fmt.Sprintf("%s %d %d\n", id.Generation, stat.Dev, stat.Ino)
	state, err := openExistingStateDir(repo)
	if err != nil {
		return err
	}
	defer state.Close()
	key := privateObjectsKey(id)
	data, err := safefile.ReadRegular(state, key, 256)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if string(data) == want {
		return nil
	}
	if !locked {
		unlock, ok := TryLockState(repo, id.Name)
		if !ok {
			return fmt.Errorf("could not lock fork %s to separate its Git objects, retry after the current operation", id.Name)
		}
		defer unlock()
		return EnsurePrivateObjectsLocked(repo, id)
	}

	// Do not disturb a running worker. A controller can launch its own boxes
	// once the migration is recorded. A retry skips every completed file.
	// A generation anchor requires the state directory and fork to share
	// a filesystem. Keep incomplete writes here, where no worker can reach
	// them. This one name belongs to this generation and this lock.
	tmp := key + ".copy"
	if err := unix.Unlinkat(int(state.Fd()), tmp, 0); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	checked := false
	if err := walkSharedObjects(objects, 0, func(dir *os.File, name string) error {
		if !checked {
			if NeedsStop(repo, id.Name) {
				return fmt.Errorf("fork %s still has a worker, retry after it stops", id.Name)
			}
			if err := RequireNoForkExecutionsLocked(repo, id); err != nil {
				return err
			}
			checked = true
		}
		return detachForkObject(dir, name, state, tmp)
	}); err != nil {
		if errors.Is(err, unix.ENOSPC) || errors.Is(err, unix.EDQUOT) {
			return fmt.Errorf("separate Git objects for fork %s: free space and retry, completed copies will be reused: %w", id.Name, err)
		}
		return fmt.Errorf("separate Git objects for fork %s: %w", id.Name, err)
	}
	current, err := openForkObjects(repo, id)
	if err != nil {
		return err
	}
	if current == nil {
		return errors.New("fork object store disappeared")
	}
	defer current.Close()
	now, err := current.Stat()
	if err != nil || !os.SameFile(info, now) {
		return errors.New("fork object store changed")
	}
	if err := walkSharedObjects(current, 0, func(*os.File, string) error {
		return errors.New("fork still shares Git objects, retry with the fork idle")
	}); err != nil {
		return err
	}
	return replaceStateFile(repo, key, []byte(want))
}

func openForkObjects(repo string, id Identity) (*os.File, error) {
	root, err := OpenGenerationWorkspaceRoot(repo, id)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	dir, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	objects, err := safefile.OpenDir(dir, ".git/objects")
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return objects, err
}

func walkSharedObjects(dir *os.File, depth int, visit func(*os.File, string) error) error {
	if depth > 16 {
		return errors.New("unexpected Git object directory depth")
	}
	for {
		entries, err := dir.ReadDir(128)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		for _, entry := range entries {
			name := entry.Name()
			if entry.IsDir() {
				child, err := safefile.OpenDir(dir, name)
				if err != nil {
					return err
				}
				err = walkSharedObjects(child, depth+1, visit)
				child.Close()
				if err != nil {
					return err
				}
				continue
			}
			var st unix.Stat_t
			if err := unix.Fstatat(int(dir.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
				return err
			}
			if st.Mode&unix.S_IFMT == unix.S_IFREG && st.Nlink > 1 {
				if err := visit(dir, name); err != nil {
					return err
				}
			}
		}
	}
}

func detachForkObject(dir *os.File, name string, state *os.File, tmp string) error {
	if strings.HasSuffix(name, ".lock") {
		return errors.New("a shared lock file is in the Git object store")
	}
	in, err := safefile.OpenRegular(dir, name)
	if err != nil {
		return err
	}
	defer in.Close()
	before, err := in.Stat()
	if err != nil {
		return err
	}
	fd := int(state.Fd())
	cloned := cloneWritableFileAt(in, fd, tmp) == nil
	flags := unix.O_RDWR | unix.O_CREAT | unix.O_EXCL | unix.O_CLOEXEC
	if cloned {
		flags = unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	}
	outFD, err := unix.Openat(fd, tmp, flags, 0600)
	if err != nil {
		return err
	}
	out := os.NewFile(uintptr(outFD), tmp)
	defer unix.Unlinkat(fd, tmp, 0)
	defer out.Close()
	if !cloned {
		if _, err := io.CopyN(out, in, before.Size()); err != nil {
			return err
		}
	}
	if err := out.Chmod(before.Mode().Perm()); err != nil {
		return err
	}
	stamp := unix.NsecToTimeval(before.ModTime().UnixMicro() * 1000)
	if err := unix.Futimes(outFD, []unix.Timeval{stamp, stamp}); err != nil {
		return err
	}
	if err := out.Sync(); err != nil {
		return err
	}
	copied, err := out.Stat()
	if err != nil {
		return err
	}
	if err := checkForkObject(state, tmp, copied); err != nil {
		return err
	}
	if err := checkForkObject(dir, name, before); err != nil {
		return err
	}
	if err := unix.Renameat(fd, tmp, int(dir.Fd()), name); err != nil {
		return err
	}
	return dir.Sync()
}

func checkForkObject(dir *os.File, name string, before os.FileInfo) error {
	f, err := safefile.OpenRegular(dir, name)
	if err != nil {
		return err
	}
	defer f.Close()
	now, err := f.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(now, before) || now.Size() != before.Size() || !now.ModTime().Equal(before.ModTime()) || now.Mode() != before.Mode() {
		return errors.New("a Git object changed during copy")
	}
	return nil
}
