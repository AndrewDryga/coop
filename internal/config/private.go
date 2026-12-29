package config

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// EnsurePrivateDir creates or tightens one host-owned directory without following a final link.
// It deliberately does not walk descendants: a private ancestor protects provider-owned state
// without changing the provider's own file modes.
func EnsurePrivateDir(path string) error {
	if err := os.MkdirAll(path, 0o700); err != nil {
		return fmt.Errorf("create private directory %s: %w", path, err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("inspect private directory %s: %w", path, err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("private path %s must be a real directory", path)
	}
	if err := os.Chmod(path, 0o700); err != nil {
		return fmt.Errorf("make directory %s owner-only: %w", path, err)
	}
	return nil
}

// ensurePrivateDirIfPresent tightens an existing host-owned directory (refusing a link or a
// non-directory) and treats a missing one as nothing to protect yet. Load uses it because every
// command loads configuration, and `coop version` on a read-only or absent HOME must still answer;
// the paths that write into the root create it owner-only themselves.
func ensurePrivateDirIfPresent(path string) error {
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return EnsurePrivateDir(path)
}

func ensurePrivateFileIfPresent(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect private file %s: %w", path, err)
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("private path %s must be a regular file", path)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return fmt.Errorf("make file %s owner-only: %w", path, err)
	}
	return nil
}

// ReadRecord decodes the JSON record at path into v and reports whether it exists. It is the one
// reader for coop's own host-only records (the task-lease registry, credential custody): no box
// mounts their folders and only coop writes them, so a read is a plain read and decode, and the
// caller checks the version and meaning. A file a box can reach goes through safefile's bounded,
// no-follow readers instead.
func ReadRecord(path string, v any) (bool, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := json.Unmarshal(data, v); err != nil {
		return false, fmt.Errorf("decode %s: %w", path, err)
	}
	return true, nil
}

// ErrLockHeld is TryLock's answer when another process holds the lock.
var ErrLockHeld = errors.New("the lock is held by another process")

// TryLock takes the host-only lock ConfigDir/.locks/<kind>-<hash of key>.lock without waiting and
// returns its release. When another process holds it, the error is ErrLockHeld and holder is that
// process's "pid N" note, so the caller can name it. An idle lock can disappear between open and flock.
// Only proceed while the name still refers to the locked inode.
func (c *Config) TryLock(kind, key string) (release func(), holder string, err error) {
	path, err := c.lockPath(kind, key)
	if err != nil {
		return nil, "", err
	}
	for range 4 {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
		if err != nil {
			return nil, "", err
		}
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			// The flock is the authority; the body only names the holder, so nobody has to walk a
			// process tree to find a stuck one.
			note, _ := os.ReadFile(path)
			_ = f.Close()
			if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
				return nil, strings.TrimSpace(string(note)), ErrLockHeld
			}
			return nil, "", err
		}
		held, err := f.Stat()
		if err != nil {
			f.Close()
			return nil, "", err
		}
		linked, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) || err == nil && !os.SameFile(held, linked) {
			f.Close()
			continue
		}
		if err != nil {
			f.Close()
			return nil, "", err
		}
		if err := f.Truncate(0); err == nil {
			_, _ = f.WriteAt([]byte(fmt.Sprintf("pid %d\n", os.Getpid())), 0)
		}
		return func() {
			_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
			_ = f.Close()
		}, "", nil
	}
	return nil, "", fmt.Errorf("lock %s kept changing", path)
}

// NoteLock replaces the note of a lock this process holds, so a process TryLock turns away can
// say what the holder is doing ("pid N, stopping"). Only the holder writes it.
func (c *Config) NoteLock(kind, key, note string) error {
	path, err := c.lockPath(kind, key)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	// Write before trimming, so a reader never finds the note empty.
	body := []byte(note + "\n")
	if _, err := f.WriteAt(body, 0); err != nil {
		return err
	}
	return f.Truncate(int64(len(body)))
}

// lockPath is ConfigDir/.locks/<kind>-<hash of key>.lock, its folder created owner-only.
func (c *Config) lockPath(kind, key string) (string, error) {
	// Production always carries a ConfigDir; an in-process test app may not, and joining "" would
	// drop a .locks/ directory into whatever the working directory happens to be.
	base := c.ConfigDir
	if base == "" {
		base = os.TempDir()
	}
	dir := filepath.Join(base, ".locks")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(key))
	return filepath.Join(dir, fmt.Sprintf("%s-%x.lock", kind, sum[:12])), nil
}

// TightenReadable makes an owner's file or folder owner-only again when only its group or world
// read and search bits are set. A sync service restores files with the account's default mode
// (Dropbox writes 0644), and those bits let nobody change the file. Write bits for anyone else, a
// link count above one or another owner are left alone, so the caller still refuses those. It
// returns the file's info as it is now.
func TightenReadable(file *os.File) (os.FileInfo, error) {
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	perm := info.Mode().Perm()
	if !ok || stat.Uid != uint32(os.Geteuid()) || perm&0o077 == 0 || perm&0o022 != 0 ||
		!info.Mode().IsRegular() && !info.IsDir() || info.Mode().IsRegular() && stat.Nlink != 1 {
		return info, nil
	}
	if err := file.Chmod(perm &^ 0o077); err != nil {
		return info, nil
	}
	return file.Stat()
}

// SweepHostLocks retires idle per-checkout lock names. The remaining kinds
// coordinate a fixed number of host slots and need no retention policy.
func (c *Config) SweepHostLocks(now time.Time) int {
	if !filepath.IsAbs(c.ConfigDir) {
		return 0
	}
	path := filepath.Join(c.ConfigDir, ".locks")
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() {
		return 0
	}
	dir, err := os.OpenRoot(path)
	if err != nil {
		return 0
	}
	defer dir.Close()
	if opened, err := dir.Stat("."); err != nil || !os.SameFile(info, opened) {
		return 0
	}
	files, err := fs.ReadDir(dir.FS(), ".")
	if err != nil {
		return 0
	}
	n := 0
	for _, entry := range files {
		kind, tail, _ := strings.Cut(entry.Name(), "-")
		if kind != "session" && kind != "ref" && kind != "loop" {
			continue
		}
		hash, ok := strings.CutSuffix(tail, ".lock")
		if !ok || len(hash) != 24 || strings.Trim(hash, "0123456789abcdef") != "" {
			continue
		}
		if RemoveIdleLock(dir, entry.Name(), now, nil) {
			n++
		}
	}
	return n
}

// RemoveIdleLock only applies to lock users that recheck the inode after
// flock. Check eligibility before competing with readers and again under
// exclusive ownership. Never wait on another process's live lock.
func RemoveIdleLock(dir *os.Root, name string, now time.Time, eligible func(os.FileInfo) bool) bool {
	idle := func(info os.FileInfo) bool {
		return info.Mode().IsRegular() && now.Sub(info.ModTime()) >= 24*time.Hour && (eligible == nil || eligible(info))
	}
	before, err := dir.Lstat(name)
	if err != nil || !idle(before) {
		return false
	}
	f, err := dir.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return false
	}
	held, err := f.Stat()
	if err != nil || !os.SameFile(before, held) || !idle(held) {
		return false
	}
	linked, err := dir.Lstat(name)
	return err == nil && os.SameFile(held, linked) && dir.Remove(name) == nil
}
