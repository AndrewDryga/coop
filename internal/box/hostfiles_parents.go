package box

import (
	"errors"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/AndrewDryga/coop/internal/hostsurface"
	"github.com/AndrewDryga/coop/internal/safefile"
	"golang.org/x/sys/unix"
)

// The review binds folders, not file inodes. Editors routinely replace a file
// with identical bytes. Moving a whole folder changes where we would publish.
// The zero pair records a missing component, including missing descendants.
type hostFileParents map[string][2]uint64

const publishDir = hostsurface.ClaudeDir + "/" + hostFilesStaging

type parentWalk int

const (
	recordParent parentWalk = iota
	checkParent
	createParent
)

func (r *HostFilesReview) reviewParents(root *os.File) error {
	r.parents = make(hostFileParents)
	for _, c := range r.Applicable() {
		if err := r.parents.visit(root, c, recordParent); err != nil {
			return err
		}
	}
	return nil
}

func (c HostFileChange) parentPaths() []string {
	// Even a deletion needs staging if a later edit fails and we restore it.
	names := []string{path.Dir(c.Path), publishDir}
	for _, h := range c.helpers {
		names = append(names, path.Dir(h.Resolved))
		links := strings.Split(h.Links, "\x00")
		for i := 0; i+1 < len(links); i += 2 {
			names = append(names, path.Dir(links[i]))
		}
	}
	return names
}

func (p hostFileParents) visit(root *os.File, c HostFileChange, op parentWalk) error {
	for _, name := range c.parentPaths() {
		dir, err := p.walk(root, name, op)
		if dir != nil {
			dir.Close()
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// walk opens a reviewed folder without following links. Only a successful
// mkdir by this transaction can turn a missing entry into an existing one.
// Sibling writes and rollback then use that very same folder.
func (p hostFileParents) walk(root *os.File, name string, op parentWalk) (*os.File, error) {
	if !filepath.IsLocal(name) || path.Clean(name) != name {
		return nil, ErrHostFilesChanged
	}
	dir, err := safefile.OpenRoot(root.Name())
	if err != nil || !sameOpenDir(dir, root) {
		if dir != nil {
			dir.Close()
		}
		return nil, ErrHostFilesChanged
	}
	at := "."
	for _, part := range strings.Split("./"+name, "/") {
		made := false
		if part != "." {
			at = path.Join(at, part)
			if dir != nil {
				next, err := safefile.OpenDir(dir, part)
				want, known := p[at]
				if errors.Is(err, os.ErrNotExist) && op == createParent && known && want == [2]uint64{} {
					mode := uint32(0755)
					if at == publishDir {
						mode = 0700
					}
					err = unix.Mkdirat(int(dir.Fd()), part, mode)
					if err == nil {
						made = true
						next, err = safefile.OpenDir(dir, part)
					}
				}
				dir.Close()
				if err != nil && (op == createParent || !errors.Is(err, os.ErrNotExist)) {
					return nil, errors.Join(ErrHostFilesChanged, err)
				}
				dir = next
			}
		}
		var got [2]uint64
		if dir != nil {
			var st unix.Stat_t
			if err := unix.Fstat(int(dir.Fd()), &st); err != nil {
				dir.Close()
				return nil, err
			}
			got = [2]uint64{uint64(st.Dev), uint64(st.Ino)}
		}
		want, known := p[at]
		if op == recordParent && !known || made {
			p[at] = got
		} else if !known || got != want {
			if dir != nil {
				dir.Close()
			}
			return nil, ErrHostFilesChanged
		}
	}
	return dir, nil
}

func sameOpenDir(a, b *os.File) bool {
	x, err := a.Stat()
	if err != nil {
		return false
	}
	y, err := b.Stat()
	return err == nil && os.SameFile(x, y)
}

func (p hostFileParents) verifyDir(root *os.File, name string, pinned *os.File) error {
	now, err := p.walk(root, name, checkParent)
	if err != nil || now == nil {
		return ErrHostFilesChanged
	}
	defer now.Close()
	if !sameOpenDir(now, pinned) {
		return ErrHostFilesChanged
	}
	return nil
}
