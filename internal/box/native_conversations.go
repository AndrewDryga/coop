package box

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/safefile"
	"golang.org/x/sys/unix"
)

const conversationStore = ".coop-history"
const lastConversations = "last_conversations.json"

type conversationLaunch struct {
	adapter              agents.ConversationSettings
	before               personalSnapshot
	state, workdir, last string
	initial              []byte
	masked               []string
	badList              bool
}

func (h personalFolder) prepareConversations(spec *RunSpec, adapter agents.ConversationSettings, dir string) (*conversationLaunch, error) {
	state, index, folders := adapter.ConversationStorage()
	before, err := h.read()
	if err != nil {
		return nil, err
	}
	name := h.owner.Provider
	launch := &conversationLaunch{adapter: adapter, before: before, state: state, workdir: resolveWorkdir(*spec, h.cfg)}
	if !accountNameValid(state) || !accountNameValid(index) || before.Owner != h.owner {
		return nil, os.ErrInvalid
	}
	home, err := safefile.OpenRoot(filepath.Join(h.dir, "home"))
	if err != nil {
		return nil, err
	}
	defer home.Close()
	// The existing index and its WAL stay in one directory. Only the
	// guest gets links. The host reader keeps its original no-follow path.
	store, err := conversationDir(home, state)
	if err != nil {
		return nil, err
	}
	defer store.Close()
	if err := os.Mkdir(filepath.Join(dir, conversationStore), 0700); err != nil {
		return nil, err
	}
	dest := filepath.Join(dir, state)
	if err := os.Mkdir(dest, 0700); err != nil {
		return nil, err
	}
	for _, folder := range folders {
		child, err := conversationDir(store, folder)
		if err != nil {
			return nil, err
		}
		child.Close()
	}
	for _, leaf := range append(folders, index) {
		if err := os.Symlink(filepath.Join("..", conversationStore, leaf), filepath.Join(dest, leaf)); err != nil {
			return nil, err
		}
	}
	if file, ok := before.Files["settings.json"]; ok {
		if len(before.Files) != 1 {
			return nil, os.ErrInvalid
		}
		if err := os.WriteFile(filepath.Join(dest, "settings.json"), file.Data, 0600); err != nil {
			return nil, err
		}
	}
	provider, _ := agents.Get(name)
	// The index must stay next to its WAL. Hide the legacy settings and
	// sign-in in that directory even from clients reading the storage path.
	hide := []string{"settings.json"}
	for _, artifact := range provider.NativeCredentials().Artifacts {
		if filepath.Dir(artifact.Name) == state {
			hide = append(hide, filepath.Base(artifact.Name))
		}
	}
	for _, file := range hide {
		entry, err := safefile.OpenRegular(store, file)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		entry.Close()
		launch.masked = append(launch.masked, file)
	}
	if err := provider.EnsureDefaults(h.cfg.WithNativeHomes(map[string]string{name: dir}), launch.workdir); err != nil {
		return nil, err
	}
	cache, err := conversationDir(store, "cache")
	if err != nil {
		return nil, err
	}
	defer cache.Close()
	// A malformed hint cannot make an otherwise recoverable database
	// unusable. Preserve the legacy file and rely on the index this time.
	entries, err := conversationList(cache)
	launch.badList = err != nil
	if last := entries[launch.workdir]; agents.ValidSessionID(last) {
		launch.last = last
		data, _ := json.Marshal(map[string]string{launch.workdir: last})
		if err := os.WriteFile(filepath.Join(dest, "cache", lastConversations), data, 0600); err != nil {
			return nil, err
		}
	}
	root, err := safefile.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if launch.initial, err = launch.preferences(root); err != nil {
		return nil, err
	}
	if spec.editableHomes == nil {
		spec.editableHomes = make(map[string]editableHome)
	}
	spec.editableHomes[name] = editableHome{dir: dir, store: state}
	return launch, nil
}

func conversationDir(parent *os.File, name string) (*os.File, error) {
	if !accountNameValid(name) {
		return nil, os.ErrInvalid
	}
	if err := unix.Mkdirat(int(parent.Fd()), name, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	return safefile.OpenDir(parent, name)
}

func conversationList(cache *os.File) (map[string]string, error) {
	body, err := safefile.ReadRegular(cache, lastConversations, 1<<20)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	var result map[string]string
	if json.Unmarshal(body, &result) != nil || result == nil {
		return nil, fmt.Errorf("invalid conversation list in %s", cache.Name())
	}
	return result, nil
}

func (l *conversationLaunch) preferences(root *os.File) ([]byte, error) {
	body, err := safefile.ReadRegular(root, filepath.Join(l.state, "settings.json"), 4<<20)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return l.adapter.ConversationPreferences(body, l.workdir)
}

func (l *conversationLaunch) save(h personalFolder, dir string) error {
	root, err := safefile.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	lastErr := l.saveLast(h, root)
	after, err := l.preferences(root)
	if err != nil || bytes.Equal(l.initial, after) {
		return errors.Join(lastErr, err)
	}
	files := map[string]personalFile{}
	if len(after) > 0 {
		files["settings.json"] = personalFile{Data: after}
	}
	return errors.Join(lastErr, h.saveChanges(context.Background(), l.before, files))
}

// Never copy back a launch's whole cache. Merge the current workspace only
// while holding the home lock. An unchanged client cannot rewind a later run.
func (l *conversationLaunch) saveLast(h personalFolder, root *os.File) error {
	if l.badList {
		return nil
	}
	cache, err := safefile.OpenDir(root, filepath.Join(l.state, "cache"))
	if err != nil {
		return err
	}
	next, err := conversationList(cache)
	cache.Close()
	if err != nil {
		return err
	}
	id := next[l.workdir]
	if id == l.last || id == "" {
		return nil
	}
	if !agents.ValidSessionID(id) {
		return errors.New("invalid last conversation ID")
	}
	return h.update(context.Background(), func(authority *accountAuthorityRoot, _ personalSnapshot) error {
		dst, err := safefile.OpenDir(authority.fd, filepath.Join("home", l.state, "cache"))
		if err != nil {
			return err
		}
		defer dst.Close()
		entries, err := conversationList(dst)
		if err != nil {
			return err
		}
		if entries[l.workdir] != l.last {
			// A concurrent session already published a newer resume hint.
			// Both conversations remain available in the shared index.
			return nil
		}
		entries[l.workdir] = id
		body, err := json.Marshal(entries)
		if err != nil {
			return err
		}
		if len(body) > 1<<20 {
			return errors.New("conversation list exceeds 1 MiB")
		}
		// Stage outside guest writes. Anchor the rename to the opened cache.
		tmp, err := os.CreateTemp(authority.path, "last-conversations-")
		if err != nil {
			return err
		}
		defer os.Remove(tmp.Name())
		_, err = tmp.Write(body)
		if err = errors.Join(err, tmp.Close()); err != nil {
			return err
		}
		return unix.Renameat(int(authority.fd.Fd()), filepath.Base(tmp.Name()), int(dst.Fd()), lastConversations)
	})
}
