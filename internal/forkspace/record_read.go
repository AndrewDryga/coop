package forkspace

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"syscall"
)

// recordFolder is where a record is read: an os.Root, or the filesystem by full path.
type recordFolder interface {
	Lstat(name string) (fs.FileInfo, error)
	OpenFile(name string, flag int, perm fs.FileMode) (*os.File, error)
}

type byPath struct{}

func (byPath) Lstat(name string) (fs.FileInfo, error) { return os.Lstat(name) }
func (byPath) OpenFile(name string, flag int, perm fs.FileMode) (*os.File, error) {
	return os.OpenFile(name, flag, perm)
}

// ReadRecord reads path, a record a box can write: a regular file with one name and at most limit
// bytes, checked without following a link and read from that same inode, opened without waiting
// on a FIFO. A refusal names what and the kind of thing found; a missing record matches
// os.ErrNotExist.
func ReadRecord(path, what string, limit int64) ([]byte, error) {
	return readRecord(byPath{}, path, what, limit, true)
}

// ReadRecordIn is ReadRecord for name inside root.
func ReadRecordIn(root *os.Root, name, what string, limit int64) ([]byte, error) {
	return readRecord(root, name, what, limit, true)
}

// recordLookups is how many times readRecord looks a record up before it gives up on a name that
// keeps changing under the read. Each change is one writer's rename or removal, so the second look
// all but always settles.
const recordLookups = 8

// errRecordChanged is readRecordOnce's answer when the name was removed or replaced during the
// attempt, so the attempt says nothing about the record.
var errRecordChanged = errors.New("record changed during the read")

// readRecord is ReadRecord in folder; singleLink false also accepts a file with other names, as a
// git pointer may have.
//
// A writer may replace a record by rename, or remove it, while it is read. The read then looks
// the name up again instead of answering from a file the name no longer has: only a fresh lookup
// tells a removed record (absent) from a replaced one (the new file). Every attempt reads only a
// file that passed all the checks in that same attempt.
func readRecord(folder recordFolder, name, what string, limit int64, singleLink bool) ([]byte, error) {
	for range recordLookups {
		data, err := readRecordOnce(folder, name, what, limit, singleLink)
		if !errors.Is(err, errRecordChanged) {
			return data, err
		}
	}
	return nil, fmt.Errorf("%s kept changing while Coop was reading it", what)
}

func readRecordOnce(folder recordFolder, name, what string, limit int64, singleLink bool) ([]byte, error) {
	before, err := folder.Lstat(name)
	if err != nil {
		return nil, err
	}
	// No link left: the lookup raced a removal or a rename over the name and answered with the file
	// the name had before, as macOS often does. That file is gone, but the name may hold a new one.
	// Only where one name is required: a git pointer's link count was never read, and the check
	// after the open covers its replacement.
	if stat, ok := before.Sys().(*syscall.Stat_t); singleLink && ok && stat.Nlink == 0 {
		return nil, errRecordChanged
	}
	if err := boundedRecord(before, what, limit, singleLink); err != nil {
		return nil, err
	}
	f, err := folder.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	after, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(before, after) {
		return nil, errRecordChanged // replaced between the lookup and the open
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%s is larger than %d bytes", what, limit)
	}
	return data, nil
}

// boundedRecord refuses anything but a regular file of at most limit bytes (with one name when
// singleLink), naming what was found instead.
func boundedRecord(info fs.FileInfo, what string, limit int64, singleLink bool) error {
	mode := info.Mode()
	switch {
	case mode&fs.ModeSymlink != 0:
		return fmt.Errorf("%s is a link, not a file Coop wrote", what)
	case mode.IsDir():
		return fmt.Errorf("%s is a folder, not a file Coop wrote", what)
	case mode&fs.ModeNamedPipe != 0:
		return fmt.Errorf("%s is a named pipe, not a file Coop wrote", what)
	case mode&fs.ModeSocket != 0:
		return fmt.Errorf("%s is a socket, not a file Coop wrote", what)
	case mode&(fs.ModeDevice|fs.ModeCharDevice) != 0:
		return fmt.Errorf("%s is a device, not a file Coop wrote", what)
	case !mode.IsRegular():
		return fmt.Errorf("%s is not a regular file", what)
	case info.Size() < 0 || info.Size() > limit:
		return fmt.Errorf("%s is larger than %d bytes", what, limit)
	}
	if !singleLink {
		return nil
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return errors.New(what + " has no file status to check")
	}
	if stat.Nlink != 1 {
		return fmt.Errorf("%s has another name (a hard link), not a file Coop wrote", what)
	}
	return nil
}
