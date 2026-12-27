package box

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/safefile"
	"golang.org/x/sys/unix"
)

type editableHome struct {
	dir     string
	history []string
	store   string // conversation index with its live WAL and sidecars
	initial map[string]personalFile
	files   *historyFiles
	plugins personalSnapshot
}

// A client may replace its settings atomically. Give it a fresh parent
// directory and keep only its conversations across launches.
func (h personalFolder) prepareEditable(spec *RunSpec, adapter agents.EditableSettings, dir string, before personalSnapshot) error {
	name := h.owner.Provider
	file := adapter.SettingsFile()
	histories := []string{adapter.SettingsHistoryDir()}
	if a, ok := adapter.(agents.HistorySidecars); ok {
		histories = append(histories, a.HistorySidecars()...)
	}
	if before.Owner != h.owner || !accountNameValid(file) {
		return errors.New("invalid editable provider home")
	}
	home, err := safefile.OpenRoot(filepath.Join(h.dir, "home"))
	if err != nil {
		return err
	}
	defer home.Close()
	for _, history := range histories {
		if !accountNameValid(history) || history == file {
			return errors.New("invalid provider history folder")
		}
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
		if account.slot != "" || account.agent.Name() != name {
			continue
		}
		for path, body := range account.seed.Files {
			if !accountNameValid(path) || path == file || slices.Contains(histories, path) {
				return errors.New("invalid provider sign-in marker")
			}
			if err := os.WriteFile(filepath.Join(dir, path), body, 0600); err != nil {
				return err
			}
		}
	}
	// Regenerate first-run answers and current-workspace trust beside the
	// selected public identity. Never copy the previous native account file.
	var files *historyFiles
	var plugins personalSnapshot
	if a, ok := adapter.(agents.HistorySidecars); ok {
		plugins, err = h.plugins().launchPlugins(dir)
		if err != nil {
			return err
		}
		files = &historyFiles{adapter: a}
		if err := files.seed(h.dir, dir); err != nil {
			return err
		}
	}
	provider, _ := agents.Get(name)
	launch := h.cfg.WithNativeHomes(map[string]string{name: dir})
	if err := provider.EnsureDefaults(launch, resolveWorkdir(*spec, h.cfg)); err != nil {
		return err
	}
	if files != nil && len(plugins.Files) > 0 {
		if err := files.adapter.RestoreMarketplace(dir); err != nil {
			return err
		}
	}
	if spec.editableHomes == nil {
		spec.editableHomes = make(map[string]editableHome)
	}
	initial, err := h.editableSettings(dir)
	if err != nil {
		return err
	}
	spec.editableHomes[name] = editableHome{dir: dir, history: histories, initial: initial, files: files, plugins: plugins}
	return nil
}

func (h personalFolder) editableSettings(dir string) (map[string]personalFile, error) {
	root, err := safefile.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return h.readPersonalFiles(root)
}

func (h personalFolder) finishEditable(run *nativeRun, before personalSnapshot, launch editableHome, generated bool, retain *bool) error {
	err := h.checkEditableAuth(run, launch.dir)
	if err == nil && launch.files != nil {
		err = errors.Join(launch.files.save(h, launch.dir), h.plugins().savePlugins(launch.dir, launch.plugins))
	}
	if !generated {
		// First-run answers belong to the launch. A real change is compared
		// with the last reviewed bytes for conflict detection.
		after, readErr := h.editableSettings(launch.dir)
		if readErr == nil && !maps.EqualFunc(launch.initial, after, func(a, b personalFile) bool {
			return a.Executable == b.Executable && bytes.Equal(a.Data, b.Data)
		}) {
			readErr = h.saveChanges(context.Background(), before, after)
		}
		err = errors.Join(err, readErr)
	}
	return h.cleanupPersonal(launch.dir, retain, err)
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
	var seed agents.NativeBrokerSeed
	for _, account := range run.accountsOrNone() {
		if account.agent.Name() != h.owner.Provider {
			continue
		}
		seed = account.seed
		break
	}
	if seed.Marker == "" {
		// An offline client may have saved its first-run answers without signing in.
		for name := range files {
			if !slices.Contains(native.Broker.MergeJSON, name) {
				return errors.New("unexpected offline sign-in retained privately. Use coop login to change accounts")
			}
		}
	}
	if native.Broker.Check(files, seed) == nil {
		return nil
	}
	return errors.New("unexpected local sign-in retained privately. Use coop login to change accounts")
}
