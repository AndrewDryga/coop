package box

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/safefile"
	"golang.org/x/sys/unix"
)

// SavedCheckout describes a host checkpoint. Discovery never retires a
// writer or grants admission to run against the previous policy.
type SavedCheckout struct {
	Key, Directory string
	Updated        time.Time
	CheckRuntime   bool
	// Commits of the session that wait in the project's store. A person
	// applies them, because the checkout does not open again.
	Offers []SharedCommits
}

// SavedCheckouts lists released checkpoints, newest first. Never discover
// paths or commands by reading an untrusted working tree.
func SavedCheckouts(repo string) ([]SavedCheckout, error) {
	root, err := forkspace.OpenStateRoot(repo, "local-sessions", false)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer root.Close()
	dir, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	var out []SavedCheckout
	for _, entry := range entries {
		key := entry.Name()
		if !entry.IsDir() || len(key) != 32 || !lowerHex(key) {
			continue
		}
		if row, ok := savedCheckout(repo, key); ok {
			out = append(out, row)
		}
	}
	for i := range out {
		// Name them all when Git cannot tell which ones still wait.
		out[i].Offers, _ = waitingOffers(context.Background(), repo, out[i].Offers)
	}
	slices.SortFunc(out, func(a, b SavedCheckout) int {
		if n := b.Updated.Compare(a.Updated); n != 0 {
			return n
		}
		return strings.Compare(a.Key, b.Key)
	})
	return out, nil
}

func savedCheckout(repo, key string) (SavedCheckout, bool) {
	var empty SavedCheckout
	state, err := forkspace.OpenStateRoot(repo, filepath.Join("local-sessions", key), false)
	if err != nil {
		return empty, false
	}
	defer state.Close()
	lock, err := state.Open(".")
	if err != nil {
		return empty, false
	}
	defer lock.Close()
	if unix.Flock(int(lock.Fd()), unix.LOCK_SH|unix.LOCK_NB) != nil {
		return empty, false
	}
	r, err := readSessionRecord(state, repo, key)
	if err != nil {
		return empty, false
	}
	info, err := state.Lstat(workerDraftFile)
	if err != nil || !info.Mode().IsRegular() {
		return empty, false
	}
	dir, err := safefile.OpenDir(lock, r.Name)
	if err != nil {
		return empty, false
	}
	defer dir.Close()
	id, err := draftIdentity(dir)
	if err != nil || id != r.Root {
		return empty, false
	}
	// A crashed owner may have left a live mount. Only the normal
	// resume path can prove its retirement on the original runtime.
	row := SavedCheckout{Key: key, Updated: info.ModTime(), CheckRuntime: r.Owner != [2]string{}, Offers: r.Offers}
	if !row.CheckRuntime {
		row.Directory = filepath.Join(state.Name(), r.Name)
	}
	return row, true
}

// DiscardSavedCheckout is only for an owner-selected checkpoint. The checkout
// and its edit stage stay exclusively leased through the confirmation. A clean
// working tree alone would say nothing about stashes or private branches.
// confirm learns whether commits the checkout offered are deleted from the
// project's Git too. A ref for them that points elsewhere by now stays, and
// moved names it.
func DiscardSavedCheckout(repo, key string, confirm func(offered bool) error) (moved []string, err error) {
	if len(key) != 32 || !lowerHex(key) {
		return nil, errors.New("invalid session checkout key")
	}
	state, err := forkspace.OpenStateRoot(repo, filepath.Join("local-sessions", key), false)
	if err != nil {
		return nil, err
	}
	defer state.Close()
	lock, err := state.Open(".")
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	if unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil {
		return nil, errors.New("this checkout is in use")
	}
	r, err := readSessionRecord(state, repo, key)
	if err != nil {
		return nil, err
	}
	if r.Owner != [2]string{} || r.editsName() == "" {
		return nil, errors.New("resume this checkout to check its previous runtime first")
	}
	base, err := filepath.EvalSymlinks(state.Name())
	if err != nil || !gateDirectoryMatches(base, lock) {
		return nil, ErrHostFilesChanged
	}
	stage, err := safefile.OpenRoot(filepath.Join(base, r.editsName()))
	if err != nil {
		return nil, err
	}
	defer stage.Close()
	if unix.Flock(int(stage.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil {
		return nil, errors.New("an editor still uses this checkout")
	}
	edits := sourceEdits{stage: stage}
	p, err := edits.readPublication()
	if errors.Is(err, os.ErrNotExist) {
		if requests, err := edits.sessionTasks(); err != nil || len(requests) != 0 {
			return nil, ErrPendingSession
		}
	} else if err != nil || p.Phase != "installed" || !p.tasksFinished() {
		return nil, ErrPendingSession
	}
	// A failed live save can leave a displaced host file even in a
	// previous turn's stage. Never discard that file with the agent's copy.
	names, err := lock.Readdirnames(-1)
	if err != nil {
		return nil, err
	}
	for _, name := range names {
		if !strings.HasPrefix(name, r.Name+"-edits") {
			continue
		}
		dir, err := safefile.OpenDir(lock, name)
		if err != nil {
			return nil, err
		}
		entries, err := dir.Readdirnames(-1)
		dir.Close()
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			if strings.HasPrefix(entry, ".") && strings.Contains(entry, ".coop-") {
				return nil, errors.New("recover displaced host files from the checkout's edits folder first")
			}
		}
	}
	work, err := safefile.OpenDir(lock, r.Name)
	if err != nil {
		return nil, err
	}
	defer work.Close()
	if id, err := draftIdentity(work); err != nil || id != r.Root {
		return nil, ErrHostFilesChanged
	}
	var git *os.File
	if !r.Session.Folder {
		git, err = safefile.OpenDir(work, ".git")
		if err != nil {
			return nil, err
		}
		defer git.Close()
		if id, err := draftIdentity(git); err != nil || id != r.Git {
			return nil, ErrHostFilesChanged
		}
	}
	if confirm == nil {
		return nil, errors.New("checkout kept")
	}
	offers, moved, err := offerRefs(context.Background(), repo, r.Offers)
	if err != nil {
		return nil, err
	}
	if err := confirm(len(offers) != 0); err != nil {
		return nil, err
	}
	parent, ok := idleKey(repo, key, lock)
	if !ok {
		return nil, ErrHostFilesChanged
	}
	defer parent.Close()
	checkout := filepath.Join(base, r.Name)
	if !gateDirectoryMatches(checkout, work) || !gateDirectoryMatches(stage.Name(), stage) ||
		git != nil && !gateDirectoryMatches(filepath.Join(checkout, ".git"), git) {
		return nil, ErrHostFilesChanged
	}
	// Before the record that names them.
	late, err := dropOffers(context.Background(), repo, offers)
	if err != nil {
		return nil, err
	}
	moved = append(moved, late...)
	if err := state.Remove(workerDraftFile); err != nil {
		return nil, err
	}
	if err := lock.Sync(); err != nil {
		return nil, err
	}
	if err := forkspace.RemoveWorkerPolicies(state, r.Name); err != nil {
		return nil, err
	}
	for _, name := range names {
		if name != workerDraftFile {
			if err := state.RemoveAll(name); err != nil {
				return nil, err
			}
		}
	}
	return moved, parent.Remove(key)
}

func validCheckoutName(name string) bool {
	const prefix = "checkout-"
	return len(name) == len(prefix)+8 && strings.HasPrefix(name, prefix) && lowerHex(name[len(prefix):])
}
