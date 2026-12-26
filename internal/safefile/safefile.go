// Package safefile provides descriptor-relative operations that never traverse a symbolic link.
//
// os.Root confines paths, but intentionally resolves symlinks itself even when an OpenFile caller
// supplies O_NOFOLLOW. Host control files selected from a writable repository need the stronger
// property: no path component can be a symlink, and a special-file leaf is
// rejected before any read can block.
package safefile

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// OpenRoot pins a real directory at path. Callers that deliberately accept a symlink spelling for
// the selected root must resolve that spelling first; descendants are always strict.
func OpenRoot(path string) (*os.File, error) {
	// A trailing "/" or "/." makes lstat and open resolve the last component even if it is a link.
	if path != "" {
		path = filepath.Clean(path)
	}
	before, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if before.Mode()&os.ModeSymlink != 0 || !before.IsDir() {
		return nil, fmt.Errorf("%s is not a real directory", path)
	}
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	dir := os.NewFile(uintptr(fd), path)
	after, err := dir.Stat()
	if err != nil || !os.SameFile(before, after) {
		_ = dir.Close()
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%s changed while opening", path)
	}
	return dir, nil
}

// OpenDir opens rel below root without following a symlink in any component.
func OpenDir(root *os.File, rel string) (*os.File, error) {
	return openAt(root, rel, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_NONBLOCK)
}

// CloneDir opens a fresh descriptor for the same pinned directory. Unlike dup(2), the clone has
// an independent directory-read offset, so bounded scanners cannot consume a caller's descriptor.
func CloneDir(dir *os.File) (*os.File, error) {
	fd, err := unix.Openat(int(dir.Fd()), ".",
		unix.O_RDONLY|unix.O_CLOEXEC|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), dir.Name()), nil
}

const regularFlags = unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NOFOLLOW | unix.O_NONBLOCK

// OpenRegular opens a regular-file rel below root without following a symlink in any component.
func OpenRegular(root *os.File, rel string) (*os.File, error) {
	f, _, err := checkedRegular(openAt(root, rel, regularFlags))
	return f, err
}

// OpenAdmittedRegular is for copying a file from an already enumerated tree.
// The caller must verify its identity against that inventory. A single strict
// kernel lookup requires search but not read permission on parents, so it
// cannot replace the component walk for directory listings or ordinary reads.
func OpenAdmittedRegular(root *os.File, rel string) (*os.File, os.FileInfo, error) {
	parts, err := localParts(rel)
	if err != nil {
		return nil, nil, err
	}
	if len(parts) > 1 && filepath.Clean(rel) == rel {
		if fd, err := strictOpen(int(root.Fd()), rel, regularFlags); err == nil {
			return checkedRegular(os.NewFile(uintptr(fd), rel), nil)
		}
	}
	return checkedRegular(openAt(root, rel, regularFlags))
}

func checkedRegular(f *os.File, err error) (*os.File, os.FileInfo, error) {
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		_ = f.Close()
		if err != nil {
			return nil, nil, err
		}
		return nil, nil, fmt.Errorf("%s is not a regular file", f.Name())
	}
	return f, info, nil
}

// ErrNotRegular and ErrTooLarge are what a bounded read refuses: a path that is not a regular file,
// and a file larger than its limit. The refusals say so in safefile's words; a caller with its own
// matches them with errors.Is.
var (
	ErrNotRegular = errors.New("not a regular file")
	ErrTooLarge   = errors.New("larger than its limit")
)

type refusal struct {
	message string
	kind    error
}

func (r refusal) Error() string        { return r.message }
func (r refusal) Is(target error) bool { return target == r.kind }

// ReadFailure is an inspect or read failure of a file a bounded read already opened. Its text is
// the system's own; Stage says which step failed.
type ReadFailure struct {
	Stage string // "inspect" or "read"
	Err   error
}

func (f *ReadFailure) Error() string { return f.Err.Error() }
func (f *ReadFailure) Unwrap() error { return f.Err }

// ReadRegular reads at most limit bytes from a strict regular-file path: no component may be a
// link, and the open never waits on a FIFO.
func ReadRegular(root *os.File, rel string, limit int64) ([]byte, error) {
	if limit < 0 {
		return nil, errors.New("negative file limit")
	}
	f, err := openAt(root, rel, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK)
	if err != nil {
		return nil, err
	}
	return readBounded(f, rel, limit)
}

// ReadRegularIn is ReadRegular under os.Root's link rule, for a file a project may keep as a link:
// a link that stays inside root is followed, and os.Root refuses one that leads out. The two rules
// need two kinds of root: os.Root cannot refuse a link, and a raw descriptor cannot safely follow
// one.
func ReadRegularIn(root *os.Root, rel string, limit int64) ([]byte, error) {
	if limit < 0 {
		return nil, errors.New("negative file limit")
	}
	f, err := root.OpenFile(rel, os.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	return readBounded(f, rel, limit)
}

// readBounded is the one bounded read both link rules share, of a file opened without waiting: a
// regular file of at most limit bytes. It closes f.
func readBounded(f *os.File, rel string, limit int64) ([]byte, error) {
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, &ReadFailure{Stage: "inspect", Err: err}
	}
	if !info.Mode().IsRegular() {
		return nil, refusal{rel + " is not a regular file", ErrNotRegular}
	}
	tooLarge := refusal{fmt.Sprintf("%s exceeds %d bytes", rel, limit), ErrTooLarge}
	if info.Size() < 0 || info.Size() > limit {
		return nil, tooLarge
	}
	data, err := ReadAtMost(f, limit+1, info.Size())
	if err != nil {
		return nil, &ReadFailure{Stage: "read", Err: err}
	}
	if int64(len(data)) > limit {
		return nil, tooLarge
	}
	return data, nil
}

// ReadAtMost reads up to n bytes. A file may grow or shrink since stat,
// so its size is only an allocation hint. Callers read one byte past
// their limit to distinguish oversized files from exact fits.
func ReadAtMost(r io.Reader, n, size int64) ([]byte, error) {
	var b bytes.Buffer
	// Leave room for ReadFrom to check EOF without doubling the buffer.
	b.Grow(int(max(0, min(n, size, 256<<10))) + bytes.MinRead)
	_, err := b.ReadFrom(io.LimitReader(r, n))
	return b.Bytes(), err
}

// ReadLink reads one literal child link relative to an already-pinned directory. It never follows
// the link and grows its buffer rather than silently truncating a long target.
func ReadLink(dir *os.File, name string) (string, error) {
	if name == "" || name == "." || name == ".." || filepath.Base(name) != name {
		return "", fmt.Errorf("invalid link name %q", name)
	}
	for size := 256; size <= 64<<10; size *= 2 {
		buf := make([]byte, size)
		n, err := unix.Readlinkat(int(dir.Fd()), name, buf)
		if err != nil {
			return "", err
		}
		if n < len(buf) {
			return string(buf[:n]), nil
		}
	}
	return "", errors.New("symbolic link target exceeds 64 KiB")
}

// LstatMode reports one literal child's type and permissions relative to a pinned directory.
// os.DirEntry.Info can fall back to the File.Name path on some platforms; fstatat keeps this
// metadata lookup under the same descriptor authority as the subsequent open/readlink.
func LstatMode(dir *os.File, name string) (os.FileMode, error) {
	if name == "" || name == "." || name == ".." || filepath.Base(name) != name {
		return 0, fmt.Errorf("invalid child name %q", name)
	}
	var stat unix.Stat_t
	if err := unix.Fstatat(int(dir.Fd()), name, &stat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return 0, err
	}
	mode := os.FileMode(stat.Mode & 0o777)
	switch stat.Mode & unix.S_IFMT {
	case unix.S_IFREG:
	case unix.S_IFDIR:
		mode |= os.ModeDir
	case unix.S_IFLNK:
		mode |= os.ModeSymlink
	case unix.S_IFIFO:
		mode |= os.ModeNamedPipe
	case unix.S_IFSOCK:
		mode |= os.ModeSocket
	case unix.S_IFCHR:
		mode |= os.ModeDevice | os.ModeCharDevice
	case unix.S_IFBLK:
		mode |= os.ModeDevice
	default:
		mode |= os.ModeIrregular
	}
	return mode, nil
}

func openAt(root *os.File, rel string, finalFlags int) (*os.File, error) {
	parts, err := localParts(rel)
	if err != nil {
		return nil, err
	}
	current := int(root.Fd())
	owned := false
	closeCurrent := func() {
		if owned {
			_ = unix.Close(current)
		}
	}
	for _, part := range parts[:len(parts)-1] {
		next, openErr := unix.Openat(current, part,
			unix.O_RDONLY|unix.O_CLOEXEC|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
		if openErr != nil {
			closeCurrent()
			return nil, openErr
		}
		closeCurrent()
		current, owned = next, true
	}
	fd, err := unix.Openat(current, parts[len(parts)-1], finalFlags, 0)
	closeCurrent()
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), rel), nil
}

func localParts(rel string) ([]string, error) {
	if rel == "" || filepath.IsAbs(rel) {
		return nil, fmt.Errorf("path %q is not a non-empty local path", rel)
	}
	clean := filepath.Clean(rel)
	if !filepath.IsLocal(clean) || clean == "." {
		return nil, fmt.Errorf("path %q is not a non-empty local path", rel)
	}
	parts := strings.Split(clean, string(filepath.Separator))
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return nil, fmt.Errorf("path %q is not a clean local path", rel)
		}
	}
	return parts, nil
}

// RenameNew atomically installs one directory entry only if the destination
// is absent. Both names must be single components under pinned directories.
func RenameNew(fromDir int, from string, toDir int, to string) error {
	if !entryName(from) || !entryName(to) {
		return os.ErrInvalid
	}
	return renameNew(fromDir, from, toDir, to)
}

// Exchange atomically swaps two existing entries under pinned directories.
func Exchange(fromDir int, from string, toDir int, to string) error {
	if !entryName(from) || !entryName(to) {
		return os.ErrInvalid
	}
	return exchange(fromDir, from, toDir, to)
}

func entryName(name string) bool {
	return name != "." && filepath.IsLocal(name) && name == filepath.Base(name)
}
