package box

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"

	"github.com/AndrewDryga/coop/internal/randid"
	"github.com/AndrewDryga/coop/internal/safefile"
	"golang.org/x/sys/unix"
)

// The manifest records the prefix before publication starts. Bound the
// readable part so even a maximum-length target fits in one component.
func hostFileSlotPrefix(rel string) string {
	sum := sha256.Sum256([]byte(rel))
	name := path.Base(rel)
	if len(name) > 128 {
		name = "file"
	}
	return fmt.Sprintf(".%s.coop-%x-", name, sum[:12])
}

func hostFileSlot(rel string) string {
	return hostFileSlotPrefix(rel) + randid.Hex(8)
}

func keptHostFile(stage *os.File, held string, err error) error {
	dir := publishDir
	if filepath.IsAbs(stage.Name()) {
		dir = stage.Name()
	}
	return fmt.Errorf("kept displaced file at %s: %w", filepath.Join(dir, held), err)
}

// Restoration must never overwrite a second editor save.
func putBack(stage *os.File, held string, dir *os.File, name string) error {
	if err := safefile.RenameNew(int(stage.Fd()), held, int(dir.Fd()), name); err != nil {
		return keptHostFile(stage, held, err)
	}
	return nil
}

func checkDisplaced(stage *os.File, held string, dir *os.File, name, expected string, mode fs.FileMode) error {
	if err := publishStep("displaced", dir, name); err != nil {
		return err
	}
	// A folder here reads as no file, which an empty digest would match.
	var st unix.Stat_t
	if err := unix.Fstatat(int(stage.Fd()), held, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil || st.Mode&unix.S_IFMT != unix.S_IFREG {
		return ErrHostFilesChanged
	}
	file, ok := readSourceInto(stage, held, io.Discard)
	if !ok || !file.matches(expected, mode) {
		return ErrHostFilesChanged
	}
	return unix.Unlinkat(int(stage.Fd()), held, 0)
}

// Move the actual entry under the protected directory before checking it.
// A direct unlink of the host path could delete an unreviewed replacement.
func (s *hostFileStaging) removeReviewed(dir *os.File, rel, expected string, mode fs.FileMode) error {
	stage, err := s.open()
	if err != nil {
		return err
	}
	if err := s.verify(dir, rel); err != nil {
		return err
	}
	return removeReviewed(stage, dir, rel, expected, mode)
}

func removeReviewed(stage, dir *os.File, rel, expected string, mode fs.FileMode) error {
	name, held := path.Base(rel), hostFileSlot(rel)
	if err := publishStep("removing", dir, name); err != nil {
		return err
	}
	if err := safefile.RenameNew(int(dir.Fd()), name, int(stage.Fd()), held); err != nil {
		return err
	}
	if err := checkDisplaced(stage, held, dir, name, expected, mode); err != nil {
		return errors.Join(err, putBack(stage, held, dir, name))
	}
	return nil
}

// Report removal separately from cleanup. An unlink error in staging
// must not suppress restoration of the original at its now-empty name.
func holdAndRemove(stage, dir *os.File, rel string, ours func(string) bool) (bool, error) {
	name, held := path.Base(rel), hostFileSlot(rel)
	if err := safefile.RenameNew(int(dir.Fd()), name, int(stage.Fd()), held); err != nil {
		return false, err
	}
	if !ours(held) {
		return false, errors.Join(ErrHostFilesChanged, putBack(stage, held, dir, name))
	}
	if err := unix.Unlinkat(int(stage.Fd()), held, 0); err != nil {
		return true, keptHostFile(stage, held, err)
	}
	return true, nil
}
