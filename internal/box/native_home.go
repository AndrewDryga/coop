package box

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/randid"
	"github.com/AndrewDryga/coop/internal/ui"
)

// Ownership is outside the mounted home. A writable native index or settings file
// cannot change which repository/account the host will select on the next launch.
type nativeHomeOwner struct {
	Version    int                  `json:"version"`
	Provider   string               `json:"provider"`
	Account    string               `json:"account,omitempty"`
	Project    string               `json:"project"`
	Generation forkspace.Generation `json:"generation,omitempty"`
	ACP        bool                 `json:"acp"`
}

func (d historyDomain) owner(provider, account string, acp bool) nativeHomeOwner {
	version := 1
	if d.generation != "" {
		version = 2
	}
	return nativeHomeOwner{Version: version, Provider: provider, Account: account, Project: d.project, Generation: d.generation, ACP: acp}
}

// PrepareNativeHome selects the complete native state domain before both host
// resume lookup and launch, creating it on first use.
func PrepareNativeHome(ctx context.Context, cfg *config.Config, provider, account, repo string, acp bool) (string, error) {
	ag, ok := agents.Get(provider)
	if !ok {
		return "", errors.New("unknown native home provider")
	}
	if _, err := NativeHomePath(cfg, provider, account, repo, acp); err != nil {
		return "", err
	}
	if !acp {
		// The lock sits beside the account's folder, so a name that leaves it would write the lock
		// wherever it points. Refuse it first.
		if name := account; name != "" && !accountNameValid(name) {
			return "", fmt.Errorf("invalid native account selection")
		}
		release, err := lockAccountHomes(ctx, HistoryAccountRoot(cfg, provider, account), false)
		if err != nil {
			return "", err
		}
		defer release()
	}
	inHome := func(home string) *config.Config { return cfg.WithNativeHomes(map[string]string{provider: home}) }
	var refresh func(string) error
	_, privateState := ag.(agents.ConversationSettings)
	if refresher, ok := ag.(agents.DefaultsRefresher); ok && !privateState {
		refresh = func(home string) error { return refresher.RefreshDefaults(inHome(home), Workdir(cfg, repo)) }
	}
	return prepareNativeHome(ctx, cfg, provider, account, repo, acp, func(home string) error {
		if state, ok := ag.(agents.ConversationSettings); ok {
			// Only the conversation store is durable. Generate onboarding and
			// workspace trust in the per-launch copy, even on first use.
			dir, _, _ := state.ConversationStorage()
			return os.MkdirAll(filepath.Join(home, dir, "cache"), 0700)
		}
		return ag.EnsureDefaults(inHome(home), Workdir(cfg, repo))
	}, refresh)
}

// A nested bind must cover the intended folder in the provider home. Never follow
// a redirect or replace user data to make room for it.
func checkSnapshotFolder(cfg *config.Config, name, leaf string) error {
	if !filepath.IsLocal(leaf) || leaf == "." || filepath.Base(leaf) != leaf {
		return fmt.Errorf("invalid shell snapshot folder for %s", name)
	}
	home, err := cfg.NativeHome(name)
	if err != nil {
		return err
	}
	dir := filepath.Join(home, leaf)
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect shell snapshots for %s: %w", name, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("%s needs a directory for shell snapshots. Move the file or link at %s aside and retry", name, dir)
	}
	return nil
}

// Never bind a file over a link or directory in a reused home. The old
// entries remain under the mounts, untouched even on an interrupted launch.
func checkModelCacheTarget(cfg *config.Config, name, leaf string) error {
	return checkNativeFileTarget(cfg, name, leaf, "model cache")
}

func checkNativeFileTarget(cfg *config.Config, name, leaf, purpose string) error {
	if !filepath.IsLocal(leaf) || leaf == "." || filepath.Base(leaf) != leaf || strings.ContainsAny(leaf, ":,\r\n") {
		return fmt.Errorf("invalid %s file for %s", purpose, name)
	}
	home, err := cfg.NativeHome(name)
	if err != nil {
		return err
	}
	file := filepath.Join(home, leaf)
	info, err := os.Lstat(file)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect %s for %s: %w", purpose, name, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s needs a regular file for its %s. Move the folder or link at %s aside and retry", name, purpose, file)
	}
	return nil
}

// setAsideUnpublishedHome moves a home whose setup never published to a unique name beside it. A
// home that anything used (its auth custody, or an imports folder this build never writes) is refused
// instead, and left as it is.
func setAsideUnpublishedHome(root *accountAuthorityRoot) error {
	for _, used := range []string{"auth", "imports"} {
		if _, err := os.Lstat(filepath.Join(root.path, used)); !errors.Is(err, os.ErrNotExist) {
			return errors.Join(errors.New("the home was used before its setup finished; preserve it for recovery"), err)
		}
	}
	return os.Rename(filepath.Join(root.path, "home"), filepath.Join(root.path, ".home-abandoned-"+randid.Hex(8)))
}

// prepareNativeHome creates one complete native rename domain. The seed callback
// runs only for a new home, before publication; existing native settings are never
// re-seeded. A home whose setup never published is set aside and seeded again. The
// refresh callback, when there is one, runs for a published home at every launch, under the
// same lock: it fills what the agent itself dropped or a new folder never had, and never re-seeds.
func prepareNativeHome(ctx context.Context, cfg *config.Config, provider, account, repo string, acp bool,
	seed, refresh func(string) error) (string, error) {
	if cfg == nil || !accountNameValid(provider) {
		return "", errors.New("invalid native home selection")
	}
	domain, err := resolveHistory(repo)
	if err != nil {
		return "", err
	}
	key := domain.key()
	parts := []string{provider, "acp-homes", key}
	if acp {
		account = ""
	} else {
		if account == "" {
			account = config.DefaultProfile
		}
		parts = []string{provider, "native-homes", account, key}
	}
	root, err := openPrivateAccountTree(cfg.ConfigDir, parts...)
	if err != nil {
		return "", fmt.Errorf("open native home custody: %w", err)
	}
	defer root.close()
	lock, err := root.lock(ctx)
	if err != nil {
		return "", fmt.Errorf("lock native home custody: %w", err)
	}
	defer lock.Close()
	want := domain.owner(provider, account, acp)
	home := filepath.Join(root.path, "home")
	var owner nativeHomeOwner
	published, err := config.ReadRecord(filepath.Join(root.path, "owner.json"), &owner)
	if err != nil {
		return "", fmt.Errorf("read native home ownership: %w", err)
	}
	if published {
		if owner != want {
			return "", errors.New("native home belongs to another repository or account")
		}
		child, err := os.Open(home)
		if err != nil {
			return "", fmt.Errorf("open published native home: %w", err)
		}
		defer child.Close()
		// The box mounts this home and can widen its mode, and a sync service restores it with the
		// account's default (Dropbox writes 0755). Read bits alone come back off; anything wider,
		// or another owner, is refused.
		if _, err := config.TightenReadable(child); err != nil {
			return "", err
		}
		if err := privateAccountDirectory(child); err != nil {
			return "", err
		}
		// The owner record's time says when a launch last used this home: the gone-project sweep
		// keeps a home used in the last 30 days (SweepGoneProjectHomes). Best effort.
		now := time.Now()
		_ = os.Chtimes(filepath.Join(root.path, "owner.json"), now, now)
		if refresh != nil {
			if err := refresh(home); err != nil {
				return "", fmt.Errorf("refresh native home defaults at %s: %w", home, err)
			}
		}
		return home, nil
	}
	err = os.Mkdir(home, 0o700)
	if errors.Is(err, os.ErrExist) {
		// A first setup that never published left this home behind, and no box has seen it: set it
		// aside, never delete it, and set up afresh.
		if err = setAsideUnpublishedHome(root); err == nil {
			err = os.Mkdir(home, 0o700)
		}
	}
	if err != nil {
		return "", fmt.Errorf("native home initialization is incomplete at %s: %w", home, err)
	}
	if seed != nil {
		if err := seed(home); err != nil {
			return "", fmt.Errorf("initialize native home (retained at %s): %w", home, err)
		}
	}
	if domain.legacyParent != "" {
		if err := domain.importHistory(ctx, cfg, root, home, repo, want); err != nil {
			return "", fmt.Errorf("copy existing fork conversations from the retained project history: %w", err)
		}
	}
	// The seed is provider code; never publish a home it left readable by others.
	child, err := os.Open(home)
	if err != nil {
		return "", fmt.Errorf("open initial native home: %w", err)
	}
	defer child.Close()
	if err := privateAccountDirectory(child); err != nil {
		return "", err
	}
	// An ordinary fork can seed the parent's home with its own working
	// directory. Remember only the generated bytes, never a file read back
	// from the writable home. Sessions render trust for their actual workdir.
	if a, ok := agents.Get(provider); ok && seed != nil {
		if settings, ok := a.(agents.ReviewedSettings); ok {
			digest := personalHash([]byte(settings.DefaultSettings(Workdir(cfg, repo))), true)
			if err := writeAccountPrivate(root, "settings-default.json", []byte(fmt.Sprintf("%q\n", digest))); err != nil {
				return "", err
			}
		}
	}
	data, err := json.Marshal(want)
	if err != nil {
		return "", err
	}
	if domain.generation != "" {
		if current, err := resolveHistory(repo); err != nil || current != domain {
			return "", errors.Join(errors.New("fork changed while preparing its conversations"), err)
		}
	}
	// All or nothing: a half-written owner record would refuse this home forever.
	if err := writeAccountPrivate(root, "owner.json", append(data, '\n')); err != nil {
		return "", fmt.Errorf("native home publication needs recovery: %w", err)
	}
	return home, nil
}

// The v4 home belongs to the parent. Hold both custody locks while importing
// from it. Lock order is private fork then parent, never the reverse.
func (d historyDomain) importHistory(ctx context.Context, cfg *config.Config, root *accountAuthorityRoot, home, repo string, want nativeHomeOwner) error {
	parent := historyDomain{project: d.legacyParent}
	parts := []string{want.Provider, "acp-homes", parent.key()}
	if !want.ACP {
		parts = []string{want.Provider, "native-homes", want.Account, parent.key()}
	}
	path := filepath.Join(append([]string{cfg.ConfigDir}, parts...)...)
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	old, err := openPrivateAccountTree(cfg.ConfigDir, parts...)
	if err != nil {
		return err
	}
	defer old.close()
	lock, err := old.lock(ctx)
	if err != nil {
		return err
	}
	defer lock.Close()
	var owner nativeHomeOwner
	found, err := config.ReadRecord(filepath.Join(old.path, "owner.json"), &owner)
	if err != nil || !found {
		return err
	}
	if owner != parent.owner(want.Provider, want.Account, want.ACP) {
		return errors.New("the previous home has a different owner")
	}
	a, ok := agents.Get(want.Provider)
	if !ok {
		return errors.New("unknown provider for conversation import")
	}
	// Import only this generation's verified paths. A common override
	// (such as /workspace) cannot identify one fork.
	if cwd := Workdir(cfg, repo); cwd != repo && cwd != d.project {
		ui.Warning("Some older "+want.Provider+" conversations may belong to another workspace",
			"co:op kept conversations under the shared COOP_WORKDIR in the original project.",
			"Open the original project with that working directory to resume them.")
	}
	ids, err := agents.ImportForkHistory(ctx, a, filepath.Join(old.path, "home"), home, d.project, d.legacySince, repo)
	if err != nil {
		return err
	}
	if !want.ACP {
		return nil
	}
	data, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	return writeAccountPrivate(root, "imported-threads.json", data)
}

// LegacyACPThreads returns the source directory and the transcript IDs that
// made it into this exact generation. Cold editor loads resolve a binding
// before they start the provider, so prepare any existing editor homes now.
func LegacyACPThreads(ctx context.Context, cfg *config.Config, repo, bindingsDir string, completed func(string) bool) (string, map[string]map[string]bool, error) {
	d, err := resolveHistory(repo)
	if err != nil || d.legacyParent == "" {
		return "", nil, err
	}
	if bindingsDir != filepath.Join(cfg.ConfigDir, "acp-threads", d.key(), "bindings") {
		return "", nil, errors.New("fork changed before editor import")
	}
	key := historyKeyOf(d.legacyParent)
	source := filepath.Join(cfg.ConfigDir, "acp-threads", key, "bindings")
	if _, err := os.Lstat(source); errors.Is(err, os.ErrNotExist) {
		return "", nil, nil
	} else if err != nil {
		return "", nil, err
	}
	ids := map[string]map[string]bool{}
	for _, name := range agents.Names() {
		if completed(name) {
			continue
		}
		if _, err := os.Lstat(filepath.Join(cfg.ConfigDir, name, "acp-homes", key, "owner.json")); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return "", nil, err
		}
		home, err := PrepareNativeHome(ctx, cfg, name, "", repo, true)
		if err != nil {
			if ctx.Err() != nil {
				return "", nil, ctx.Err()
			}
			ui.Warning("Could not restore older "+name+" editor threads", ui.SafeInline(err.Error()), "The original history is intact. The next editor launch will retry.")
			continue
		}
		if filepath.Base(filepath.Dir(home)) != d.key() {
			return "", nil, errors.New("fork changed during editor import")
		}
		var imported map[string]bool
		if _, err := config.ReadRecord(filepath.Join(filepath.Dir(home), "imported-threads.json"), &imported); err != nil {
			return "", nil, err
		}
		ids[name] = imported
	}
	return source, ids, nil
}
