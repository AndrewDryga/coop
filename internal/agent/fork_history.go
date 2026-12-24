package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/AndrewDryga/coop/internal/safefile"
)

// ImportForkHistory seeds a new, unpublished home. Only providers which
// existed before per-generation homes need to understand the old layout.
// The receipt stays on the host so a later session cannot claim an editor ID
// by creating another transcript after the import.
func ImportForkHistory(ctx context.Context, a Agent, source, dest, cwd string, since time.Time, aliases ...string) (map[string]bool, error) {
	adapter, ok := a.(interface{ importForkHistory(*forkHistory) error })
	if !ok {
		return nil, nil
	}
	root, err := safefile.OpenRoot(source)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	m := &forkHistory{ctx: ctx, root: root, dest: dest, workspaces: append([]string{cwd}, aliases...), ids: map[string]bool{}, since: since, remaining: 1_000_000, bytes: 4 << 30}
	if err := adapter.importForkHistory(m); err != nil {
		return nil, err
	}
	return m.ids, ctx.Err()
}

type forkHistory struct {
	ctx        context.Context
	root       *os.File
	dest       string
	workspaces []string
	ids        map[string]bool
	remaining  int
	bytes      int64
	since      time.Time
}

func (m *forkHistory) each(dir string, visit func(os.DirEntry) error) error {
	d, err := safefile.OpenDir(m.root, dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer d.Close()
	for {
		entries, err := d.ReadDir(128)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		m.remaining -= len(entries)
		if m.remaining < 0 {
			return errors.New("too many files in the old conversation store")
		}
		for _, entry := range entries {
			if err := m.ctx.Err(); err != nil {
				return err
			}
			if entry.IsDir() || entry.Type().IsRegular() {
				if err := visit(entry); err != nil {
					return err
				}
			}
		}
	}
}

// Copy selected conversation data only. Both selection and copying use
// the same open file. The source home can still be in use by the parent.
func (m *forkHistory) file(rel string, selectID func(*os.File) string) error {
	src, err := safefile.OpenRegular(m.root, rel)
	if err != nil {
		return err
	}
	defer src.Close()
	info, err := src.Stat()
	if err != nil {
		return err
	}
	if selectID != nil {
		if info.ModTime().Before(m.since) {
			return nil
		}
		id := selectID(src)
		if id == "" {
			return nil
		}
		m.ids[id] = true
	}
	if info.Sys().(*syscall.Stat_t).Nlink != 1 {
		return fmt.Errorf("linked conversation file %s", rel)
	}
	if info.Size() > m.bytes {
		return errors.New("conversation import exceeds 4 GiB")
	}
	m.bytes -= info.Size()
	path := filepath.Join(m.dest, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	out, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	for left := info.Size(); left > 0; {
		if err = m.ctx.Err(); err != nil {
			break
		}
		n := min(left, 8<<20)
		if _, err = io.CopyN(out, io.NewSectionReader(src, info.Size()-left, n), n); err != nil {
			break
		}
		left -= n
	}
	if err = errors.Join(err, out.Close()); err != nil {
		return err
	}
	after, err := src.Stat()
	if err != nil {
		return err
	}
	if info.Size() != after.Size() || !info.ModTime().Equal(after.ModTime()) {
		return fmt.Errorf("conversation changed during import: %s", rel)
	}
	return os.Chtimes(path, info.ModTime(), info.ModTime())
}

func (m *forkHistory) walk(dir string, depth int, visit func(string) error) error {
	if depth > 32 {
		return errors.New("conversation history is too deeply nested")
	}
	return m.each(dir, func(e os.DirEntry) error {
		path := filepath.Join(dir, e.Name())
		if e.IsDir() {
			return m.walk(path, depth+1, visit)
		}
		return visit(path)
	})
}

// Only inside an already selected session's private history folder.
func (m *forkHistory) sidecars(dir string) error {
	return m.walk(dir, 0, func(path string) error { return m.file(path, nil) })
}
