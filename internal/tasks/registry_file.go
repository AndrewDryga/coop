package tasks

import (
	"errors"
	"fmt"
	"os"

	"github.com/AndrewDryga/coop/internal/forkspace"
)

// readForkRegistryFile gives every registry read the same bounded, single-link policy: forkspace's
// record reader. A fork's records change under its lock, which coop fork ls and coop tasks watch
// read without, so a record replaced or removed during the read is looked up again
// (forkspace.ReadSettled) instead of refused. folder is an os.Root, or forkspace.ByPath for a full
// path. Typed decoding and record custody stay with callers.
func readForkRegistryFile(folder forkspace.RecordFolder, name, kind string, limit int64) ([]byte, error) {
	return forkspace.ReadRecordIn(folder, name, kind, limit)
}

// readForkControlFile is readForkRegistryFile for a record that need not be there: a missing one
// is exists false, not an error.
func readForkControlFile(folder forkspace.RecordFolder, name, kind string, limit int64) (data []byte, exists bool, err error) {
	data, err = readForkRegistryFile(folder, name, kind, limit)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	return data, err == nil, err
}

// afterRegistryDirectoryRead lets a test change a registry, or a proposal outbox, between its
// directory read and its record reads.
var afterRegistryDirectoryRead = func() {}

// beforeRegistryRecordPublished lets a test read a registry while a new record is written but
// does not have its name yet.
var beforeRegistryRecordPublished = func() {}

// registryTemp starts the name of the file a record is written into before it is renamed into
// place. That file has no authority, and one a killed process left behind never gains any, so a
// lister skips it.
const registryTemp = ".new-"

// publishRegistryRecord writes body whole into a temporary file in root, named prefix plus a
// random suffix, and renames it to name. A record created under its own name and written
// afterwards was read empty by a reader without the fork lock.
func publishRegistryRecord(root *os.Root, prefix, name string, body []byte) error {
	f, tmp, err := forkspace.CreateTempIn(root, prefix)
	if err != nil {
		return err
	}
	defer root.Remove(tmp)
	_, writeErr := f.Write(body)
	if writeErr == nil {
		writeErr = f.Sync()
	}
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return err
	}
	return renameToFreeName(root, tmp, name)
}

// renameToFreeName gives the finished temporary file tmp the name of a new record. Renamed, not
// hard-linked: a link gives the record a second name until the temporary one is removed, and a
// reader that meets it then refuses the record. What keeps the rename from replacing a record is
// the caller's fork lock, under which it found name free: nobody else publishes that name
// meanwhile. For a caller that broke that rule the check only narrows the gap.
func renameToFreeName(root *os.Root, tmp, name string) error {
	beforeRegistryRecordPublished()
	if _, err := root.Lstat(name); err == nil {
		return fmt.Errorf("%s was created while co:op was writing it", name)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return root.Rename(tmp, name)
}
