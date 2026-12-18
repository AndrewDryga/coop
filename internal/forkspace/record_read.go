package forkspace

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"syscall"
	"time"
)

// RecordFolder is where a record is read: an os.Root, or ByPath for a full path.
type RecordFolder interface {
	Lstat(name string) (fs.FileInfo, error)
	OpenFile(name string, flag int, perm fs.FileMode) (*os.File, error)
}

// ByPath is the filesystem as a RecordFolder: a record's name in it is its full path.
type ByPath struct{}

func (ByPath) Lstat(name string) (fs.FileInfo, error) { return os.Lstat(name) }
func (ByPath) OpenFile(name string, flag int, perm fs.FileMode) (*os.File, error) {
	return os.OpenFile(name, flag, perm)
}

// ReadRecord reads path, a record a box can write: a regular file with one name and at most limit
// bytes, checked without following a link and read from that same inode, opened without waiting
// on a FIFO. A refusal names what and the kind of thing found; a missing record matches
// os.ErrNotExist.
func ReadRecord(path, what string, limit int64) ([]byte, error) {
	return readRecord(ByPath{}, path, what, limit, true)
}

// ReadRecordIn is ReadRecord for name inside folder.
func ReadRecordIn(folder RecordFolder, name, what string, limit int64) ([]byte, error) {
	return readRecord(folder, name, what, limit, true)
}

// recordLookups is how many times ReadSettled looks a record up at once before it starts to wait
// between looks. Each change is one writer's rename or removal, so the second look all but always
// settles.
const recordLookups = 8

// recordWaits are the pauses ReadSettled takes, doubling from recordWaitFirst, before it gives up
// on a name that still has not settled: about a quarter of a second in all. On btrfs a record being
// removed, or renamed over, answers for milliseconds with the file that has no link left, longer
// than the instant looks last (measured in OrbStack's Linux VM on 2026-11-28).
const (
	recordWaits     = 8
	recordWaitFirst = time.Millisecond
)

// ErrRecordChanged is one read attempt's answer when the name was removed or replaced during the
// attempt, so the attempt says nothing about the record.
var ErrRecordChanged = errors.New("record changed during the read")

// ReadSettled runs attempt, one whole read of what by its name, again while it answers
// ErrRecordChanged: recordLookups times at once, then recordWaits more times with a doubling pause
// before each. A name that never settles is refused, and that refusal is not os.ErrNotExist.
//
// A writer may replace a record by rename, or remove it, while it is read. The read then looks
// the name up again instead of answering from a file the name no longer has: only a fresh lookup
// tells a removed record (absent) from a replaced one (the new file). Every attempt reads only a
// file that passed all the checks in that same attempt.
func ReadSettled(what string, attempt func() ([]byte, error)) ([]byte, error) {
	pause := recordWaitFirst
	for look := range recordLookups + recordWaits {
		if look >= recordLookups {
			time.Sleep(pause)
			pause *= 2
		}
		data, err := attempt()
		if !errors.Is(err, ErrRecordChanged) {
			return data, err
		}
	}
	return nil, fmt.Errorf("%s kept changing while co:op was reading it", what)
}

// NoLinkLeft says a lookup answered with a file that has no name left: it raced a removal or a
// rename over the name and got the file the name had before, as macOS often does. That file is
// gone, but the name may hold a new one, so this is neither "absent" nor a hard link.
func NoLinkLeft(info fs.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Nlink == 0
}

// readRecord is ReadRecord in folder; singleLink false also accepts a file with other names, as a
// git pointer may have.
func readRecord(folder RecordFolder, name, what string, limit int64, singleLink bool) ([]byte, error) {
	return ReadSettled(what, func() ([]byte, error) { return readRecordOnce(folder, name, what, limit, singleLink) })
}

func readRecordOnce(folder RecordFolder, name, what string, limit int64, singleLink bool) ([]byte, error) {
	before, err := folder.Lstat(name)
	if err != nil {
		return nil, err
	}
	// Only where one name is required: a git pointer's link count was never read, and the check
	// after the open covers its replacement.
	if singleLink && NoLinkLeft(before) {
		return nil, ErrRecordChanged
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
		return nil, ErrRecordChanged // replaced between the lookup and the open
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
		return fmt.Errorf("%s is a link, not a file co:op wrote", what)
	case mode.IsDir():
		return fmt.Errorf("%s is a folder, not a file co:op wrote", what)
	case mode&fs.ModeNamedPipe != 0:
		return fmt.Errorf("%s is a named pipe, not a file co:op wrote", what)
	case mode&fs.ModeSocket != 0:
		return fmt.Errorf("%s is a socket, not a file co:op wrote", what)
	case mode&(fs.ModeDevice|fs.ModeCharDevice) != 0:
		return fmt.Errorf("%s is a device, not a file co:op wrote", what)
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
		return fmt.Errorf("%s has another name (a hard link), not a file co:op wrote", what)
	}
	return nil
}
