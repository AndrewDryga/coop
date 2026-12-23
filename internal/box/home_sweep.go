package box

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/runtime"
)

const (
	// GoneProjectHomeKept is how long a home whose project folder is gone stays, counted from its
	// last use, as a known project's record does (KnownProjectKept): a moved folder or a disk not
	// attached today may be back.
	GoneProjectHomeKept = KnownProjectKept
	// goneProjectHomeLimit bounds how many homes one pass removes; the next pass takes the rest.
	goneProjectHomeLimit = 1000
)

// volumeRoots are the folders removable disks are mounted under. A project whose nearest existing
// folder is one of them, or a user folder directly under one, is on a disk that is not attached.
var volumeRoots = []string{"/Volumes", "/media", "/mnt", "/run/media"}

// goneHome is one home folder the sweep found: <provider>/native-homes/<account>/<key> or
// <provider>/acp-homes/<key> under the agents folder.
type goneHome struct {
	dir, provider, account, key string
	acp                         bool
}

// SweepGoneProjectHomes removes the native and ACP homes of projects that have been gone for
// GoneProjectHomeKept, and an editor's thread bindings for that project once no ACP home of it is
// left. Nothing else removes a home but `coop credentials rm`, so every throwaway repository an
// agent ever ran in kept its home, transcripts and all, forever.
//
// A home goes only when its owner.json, which the host writes outside the mounted home, reads and
// matches the folder it is in; the project it names does not exist and is not on a disk that is
// not attached; no launch used the home for GoneProjectHomeKept; and no box the runtime lists
// mounts it. Every doubt keeps it. It is judged again under the account's homes lock and the home's
// own custody lock, which launches take, before os.RemoveAll, which follows no link. The account's
// credentials folder is never looked at. A runtime that cannot list mounts removes nothing.
func SweepGoneProjectHomes(ctx context.Context, lister mountLister, cfg *config.Config, now time.Time) (int, error) {
	if cfg == nil || cfg.ConfigDir == "" {
		return 0, nil
	}
	homes, err := listAgentHomes(cfg.ConfigDir)
	if len(homes) == 0 {
		return 0, err
	}
	mounted, listErr := lister.MountSourcesByLabel(ctx, LabelKey, LabelBox)
	if listErr != nil {
		return 0, fmt.Errorf("%w: %w", ErrMountsUnknown, listErr)
	}
	errs := []error{err}
	removed := 0
	keys := map[string]bool{}
	for _, home := range homes {
		if removed == goneProjectHomeLimit || ctx.Err() != nil {
			break
		}
		if !homeGone(home, now) || homeMounted(home.dir, mounted) {
			continue
		}
		gone, err := removeGoneHome(ctx, cfg, home, now)
		errs = append(errs, err)
		if gone {
			removed++
			keys[home.key] = true
		}
	}
	for key := range keys {
		errs = append(errs, removeOrphanThreadBindings(cfg.ConfigDir, key))
	}
	return removed, errors.Join(errs...)
}

// listAgentHomes lists every home folder under the agents folder. Links and names Coop never
// makes are skipped; a folder it cannot list hides only its own homes.
func listAgentHomes(agents string) ([]goneHome, error) {
	var homes []goneHome
	var errs []error
	providers, err := realFolders(agents)
	if err != nil {
		return nil, err
	}
	for _, provider := range providers {
		acp, err := realFolders(filepath.Join(agents, provider, "acp-homes"))
		errs = append(errs, err)
		for _, key := range acp {
			homes = append(homes, goneHome{dir: filepath.Join(agents, provider, "acp-homes", key), provider: provider, key: key, acp: true})
		}
		accounts, err := realFolders(filepath.Join(agents, provider, "native-homes"))
		errs = append(errs, err)
		for _, account := range accounts {
			keys, err := realFolders(filepath.Join(agents, provider, "native-homes", account))
			errs = append(errs, err)
			for _, key := range keys {
				homes = append(homes, goneHome{dir: filepath.Join(agents, provider, "native-homes", account, key), provider: provider, account: account, key: key})
			}
		}
	}
	return homes, errors.Join(errs...)
}

// realFolders lists the real folders in dir whose names Coop could have made; a missing dir has none.
func realFolders(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var names []string
	for _, entry := range entries {
		if entry.IsDir() && accountNameValid(entry.Name()) {
			names = append(names, entry.Name())
		}
	}
	return names, err
}

// homeGone reports whether home may go: its owner record matches it, its project is gone and not on
// a detached disk, and nothing used the home within GoneProjectHomeKept.
func homeGone(home goneHome, now time.Time) bool {
	var owner nativeHomeOwner
	ok, err := config.ReadRecord(filepath.Join(home.dir, "owner.json"), &owner)
	if err != nil || !ok {
		return false
	}
	domain := historyDomain{project: owner.Project, generation: owner.Generation}
	if owner != domain.owner(home.provider, home.account, home.acp) || !filepath.IsAbs(owner.Project) ||
		filepath.Clean(owner.Project) != owner.Project || domain.key() != home.key ||
		owner.Generation != "" && !forkspace.ValidGeneration(owner.Generation) {
		return false
	}
	info, err := os.Lstat(owner.Project)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if onDetachedVolume(owner.Project) {
			return false
		}
	case err == nil && info.IsDir() && owner.Generation != "":
		// A reused name is proof of retirement only with a different, validated binding.
		_, current, err := forkspace.ResolveProjectBinding(owner.Project)
		if err != nil || current == nil || current.Generation == owner.Generation {
			return false
		}
	default:
		return false
	}
	// Every launch sets owner.json's time (prepareNativeHome); a box can only make home's newer.
	// The folder's own time is no use: taking its custody lock can change it.
	for _, name := range []string{"owner.json", "home"} {
		info, err := os.Lstat(filepath.Join(home.dir, name))
		if err != nil || now.Sub(info.ModTime()) < GoneProjectHomeKept {
			return false
		}
	}
	return true
}

// onDetachedVolume reports whether path is on a disk that is not mounted now: the nearest folder of
// it that exists is a volume root, or a user's folder directly under one.
func onDetachedVolume(path string) bool {
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		if _, err := os.Lstat(dir); err == nil {
			return slices.Contains(volumeRoots, dir) || slices.Contains(volumeRoots, filepath.Dir(dir))
		}
		if dir == filepath.Dir(dir) {
			return false
		}
	}
}

// homeMounted reports a box that mounts dir or something in it, under its own path or the real one
// (the settings folder may be reached through a link, and a box mounts whichever path it was given).
func homeMounted(dir string, mounted map[string]runtime.MountHolder) bool {
	if _, ok := tempEntryMounted(dir, mounted); ok {
		return true
	}
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return true // cannot tell
	}
	_, ok := tempEntryMounted(real, mounted)
	return ok
}

// removeGoneHome removes home while holding what a launch takes to use it: for a native home its
// account's homes lock, then the home's own custody lock. It judges the home again under them.
func removeGoneHome(ctx context.Context, cfg *config.Config, home goneHome, now time.Time) (bool, error) {
	if !home.acp {
		release, err := LockAccountHomesForRemoval(ctx, cfg, home.provider, home.account)
		if err != nil {
			return false, err
		}
		defer release()
	}
	parts := []string{home.provider, "acp-homes", home.key}
	if !home.acp {
		parts = []string{home.provider, "native-homes", home.account, home.key}
	}
	root, err := openPrivateAccountTree(cfg.ConfigDir, parts...)
	if err != nil {
		return false, err
	}
	defer root.close()
	lock, err := root.lock(ctx)
	if err != nil {
		return false, err
	}
	defer lock.Close()
	if !homeGone(home, now) {
		return false, nil
	}
	if err := os.RemoveAll(home.dir); err != nil {
		return false, fmt.Errorf("remove the home of a gone project at %s: %w", home.dir, err)
	}
	return true, nil
}

// removeOrphanThreadBindings removes an editor's thread bindings for key (ACPThreadBindingsDir) once
// no agent has an ACP home for that project: a binding names a conversation in such a home. It holds
// the bindings' own lock, taken without waiting, so a coop acp that is using them keeps them.
func removeOrphanThreadBindings(agents, key string) error {
	if !accountNameValid(key) {
		return nil
	}
	providers, err := realFolders(agents)
	if err != nil {
		return err
	}
	for _, provider := range providers {
		if _, err := os.Lstat(filepath.Join(agents, provider, "acp-homes", key)); !errors.Is(err, fs.ErrNotExist) {
			return nil
		}
	}
	dir := filepath.Join(agents, "acp-threads", key)
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
		return nil
	}
	lock, err := os.OpenFile(filepath.Join(dir, "bindings.custody", "lock"), os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err == nil {
		defer lock.Close()
		if unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil {
			return nil
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return os.RemoveAll(dir)
}
