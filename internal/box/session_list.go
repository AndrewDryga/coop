package box

import (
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
	row := SavedCheckout{Key: key, Updated: info.ModTime(), CheckRuntime: r.Owner != [2]string{}}
	if !row.CheckRuntime {
		row.Directory = filepath.Join(state.Name(), r.Name)
	}
	return row, true
}

func validCheckoutName(name string) bool {
	const prefix = "checkout-"
	return len(name) == len(prefix)+8 && strings.HasPrefix(name, prefix) && lowerHex(name[len(prefix):])
}
