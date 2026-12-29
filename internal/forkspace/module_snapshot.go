package forkspace

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/AndrewDryga/coop/internal/hostsurface"
)

// A populated module can keep its settings in the surrounding project.
// Admit links only when copying into a private session. Operational views
// and writes still require ordinary files.
type moduleSnapshot struct {
	root, store, target string
	visible             func(string) bool
	files               map[string][]byte
	links               map[string]string
}

func (m *moduleSnapshot) exposed(rel string) bool {
	return !strings.Contains("/"+hostsurface.Key(rel)+"/", "/.git/") && m.visible(rel)
}

func (m *moduleSnapshot) read(path string) ([]byte, error) {
	if m == nil {
		return readGitConfigNoFollow(path)
	}
	rel, err := filepath.Rel(m.root, path)
	if err != nil || !filepath.IsLocal(rel) {
		return readGitConfigNoFollow(path)
	}
	linked := ""
	data, err := readVisibleInput(m.root, rel, gitConfigLimit, m.visible, func(next string) bool {
		linked = next
		return m.exposed(next)
	})
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if data == nil && err == nil {
		return nil, errors.New("module settings outside the visible checkout")
	}
	if before, ok := m.files[path]; ok {
		if m.links[path] != linked || (before == nil) != (data == nil) || !bytes.Equal(before, data) {
			return nil, errors.New("module settings changed while opening the session")
		}
	} else {
		m.files[path] = data
		m.links[path] = linked
	}
	return data, err
}

// ModuleSetting ties an approved project file to the initial projection
// in a private store. Never replace independent edits to that store.
type ModuleSetting struct {
	Source, Store, Private, Initial string
}

func (s ModuleSetting) Project(ctx context.Context, root string, raw []byte, visible func(string) bool) ([]byte, error) {
	if !filepath.IsLocal(s.Store) || !filepath.IsLocal(s.Private) || len(raw) > gitConfigLimit {
		return nil, errors.New("invalid session module setting")
	}
	records, err := gitConfigRecords(ctx, raw)
	if err != nil {
		return nil, err
	}
	include := func(value string) (string, bool) {
		if value == "" || filepath.IsAbs(value) || strings.HasPrefix(value, "~") || strings.HasPrefix(value, "%(prefix)") {
			return "", false
		}
		// Only leading .. components may be rebased. Collapsing an
		// interior one could change which directory a link reaches.
		entered := false
		for part := range strings.SplitSeq(value, "/") {
			switch part {
			case "", ".":
			case "..":
				if entered {
					return "", false
				}
			default:
				entered = true
			}
		}
		target := filepath.Join(s.Store, value)
		if !filepath.IsLocal(target) {
			return "", false
		}
		if b, err := readCheckoutInput(root, target, gitConfigLimit, visible); err != nil || b == nil {
			return "", false
		}
		path, err := filepath.Rel(filepath.Dir(s.Private), target)
		return path, err == nil
	}

	return renderSessionConfig(records, s.Source != "", include), nil
}

// CopyWorkingModule keeps the child's own HEAD, index and private reflog.
// A relative include starts in the original module store, even when the
// settings file there was itself a link.
func CopyWorkingModule(ctx context.Context, root, super, source, dst, target string, withheld, visible func(string) bool, settings *[]ModuleSetting) error {
	if !ValidObjectID(target) {
		return errors.New("invalid parent gitlink")
	}
	m := &moduleSnapshot{root: root, target: target, visible: visible, files: map[string][]byte{}, links: map[string]string{}}
	if err := copyModule(ctx, super, source, dst, "", withheld, m); err != nil {
		return err
	}
	if m.store == "" {
		return errors.New("invalid working module store")
	}
	if err := seedWorkingStore(ctx, source, dst, m.store, "", nil, source, root); err != nil {
		return err
	}
	// An in-place .git directory has no backlink, so its worktree
	// settings need not have been read during registration.
	worktree := filepath.Join(m.store, "config.worktree")
	if _, ok := m.files[worktree]; !ok {
		if _, err := m.read(worktree); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	for path := range m.files {
		if _, err := m.read(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	store, err := filepath.Rel(root, m.store)
	if err != nil {
		return err
	}
	if !filepath.IsLocal(store) {
		return nil
	}
	child, err := filepath.Rel(root, source)
	if err != nil || !filepath.IsLocal(child) {
		return errors.New("invalid module location")
	}
	for _, name := range []string{"config", "config.worktree"} {
		path := filepath.Join(m.store, name)
		raw := m.files[path]
		link := m.links[path]
		if raw == nil || link == "" && !bytes.Contains(bytes.ToLower(raw), []byte("[include")) {
			continue
		}
		setting := ModuleSetting{Source: link, Store: store, Private: filepath.Join(child, ".git", name)}
		data, err := setting.Project(ctx, root, raw, m.exposed)
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dst, ".git", name), data, 0600); err != nil {
			return err
		}
		if link != "" {
			setting.Initial = fmt.Sprintf("%x", sha256.Sum256(data))
			*settings = append(*settings, setting)
		}
	}
	return nil
}
