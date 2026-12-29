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
	"time"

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

func checkDisplaced(stage *os.File, held string, dir *os.File, name, expected string, mode fs.FileMode, guest *guestReplacements) error {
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
	if guest != nil {
		guest.keep(stage, held, file.stamp)
		return nil
	}
	return unix.Unlinkat(int(stage.Fd()), held, 0)
}

// Docker Desktop can still open the displaced inode for a few milliseconds
// after a Mac swap. Unlinking its last name immediately makes guest opens
// fail with ENOENT. Leave it in private staging through the notification,
// paying the grace period once per batch, never before the new save lands.
type guestReplacements struct {
	until time.Time
	files map[string]sourceStamp
	err   error
}

func (g *guestReplacements) keep(stage *os.File, name string, file sourceStamp) {
	if g.files == nil {
		g.files = make(map[string]sourceStamp)
	}
	if len(g.files) == 64 {
		g.finish(stage)
	}
	g.files[name] = file
	g.until = time.Now().Add(25 * time.Millisecond)
}

func (g *guestReplacements) finish(stage *os.File) {
	if len(g.files) == 0 {
		return
	}
	time.Sleep(time.Until(g.until))
	for name, stamp := range g.files {
		// An editor with the old descriptor might still have saved to it.
		var st unix.Stat_t
		err := unix.Fstatat(int(stage.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW)
		if err == nil {
			if stampOf(&st) != stamp || st.Nlink != 1 || st.Mode&unix.S_IFMT != unix.S_IFREG {
				err = ErrHostFilesChanged
			} else {
				err = unix.Unlinkat(int(stage.Fd()), name, 0)
			}
		}
		if err != nil {
			g.err = errors.Join(g.err, keptHostFile(stage, name, err))
		}
	}
	clear(g.files)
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
	if err := checkDisplaced(stage, held, dir, name, expected, mode, nil); err != nil {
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
