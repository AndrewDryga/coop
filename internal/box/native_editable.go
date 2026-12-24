package box

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/safefile"
	"golang.org/x/sys/unix"
)

type editableHome struct{ dir, history string }

// A client may replace its settings atomically. Give it a fresh parent
// directory and keep only its conversations across launches.
func (h personalFolder) prepareEditable(spec *RunSpec, adapter agents.EditableSettings, dir string, before personalSnapshot) error {
	name := h.owner.Provider
	history, file := adapter.SettingsHistoryDir(), adapter.NativeMCPFile()
	if before.Owner != h.owner || !accountNameValid(history) || !accountNameValid(file) || history == file {
		return errors.New("invalid editable provider home")
	}
	home, err := safefile.OpenRoot(filepath.Join(h.dir, "home"))
	if err != nil {
		return err
	}
	defer home.Close()
	if err := unix.Mkdirat(int(home.Fd()), history, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	sessions, err := safefile.OpenDir(home, history)
	if err != nil {
		return err
	}
	sessions.Close()
	if err := os.Mkdir(filepath.Join(dir, history), 0700); err != nil {
		return err
	}
	if _, ok := before.Files[file]; len(before.Files) > 1 || len(before.Files) == 1 && !ok {
		return errors.New("unexpected file in personal settings")
	}
	if err := seedPersonalFiles(dir, before.Files); err != nil {
		return err
	}
	// Recreate the broker's public sign-in marker from this launch's selection.
	// A previous session's auth file is never a seed.
	for _, account := range spec.native.accountsOrNone() {
		if account.agent.Name() != name {
			continue
		}
		for path, body := range account.seed.Files {
			if !accountNameValid(path) || path == file || path == history {
				return errors.New("invalid provider sign-in marker")
			}
			if err := os.WriteFile(filepath.Join(dir, path), body, 0600); err != nil {
				return err
			}
		}
	}
	if spec.editableHomes == nil {
		spec.editableHomes = make(map[string]editableHome)
	}
	spec.editableHomes[name] = editableHome{dir, history}
	return nil
}

func (h personalFolder) finishEditable(run *nativeRun, before personalSnapshot, dir string, generated bool, retain *bool) error {
	err := h.checkEditableAuth(run, dir)
	if !generated {
		// Never queue a generated MCP overlay for personal review.
		err = errors.Join(err, h.save(context.Background(), before, dir))
	}
	return h.cleanupPersonal(dir, retain, err)
}

// Preserve a sign-in made inside the client for private recovery. Never
// publish it as a personal edit, or let it select the next box's account.
func (h personalFolder) checkEditableAuth(run *nativeRun, dir string) error {
	root, err := safefile.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	provider, _ := agents.Get(h.owner.Provider)
	native := provider.NativeCredentials()
	files := map[string][]byte{}
	for _, artifact := range native.Artifacts {
		data, err := safefile.ReadRegular(root, artifact.Name, artifact.Limit)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		files[artifact.Name] = data
	}
	if len(files) == 0 {
		return nil
	}
	for _, account := range run.accountsOrNone() {
		if account.agent.Name() == h.owner.Provider && native.Broker.Check(files, account.seed) == nil {
			return nil
		}
	}
	return errors.New("unexpected local sign-in retained privately. Use coop login to change accounts")
}
