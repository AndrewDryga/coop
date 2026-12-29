package box

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/randid"
	"github.com/AndrewDryga/coop/internal/safefile"
	"golang.org/x/sys/unix"
)

// The marker is removed after the first durable session record and before the
// first writer. Reopening a record removes a marker that a stop left behind.
// Bind it to the actual work directory, not just the randomized checkout name.
func preparingMarker(name string, id [2]uint64) string {
	return fmt.Sprintf(".preparing-%s-%x-%x", name, id[0], id[1])
}

const retiredSessionPrefix = ".retired-"

// SessionStorage counts stopped local copies only. APFS may share physical blocks.
type SessionStorage struct {
	Saved       int64 `json:"saved"`
	Reclaimable int64 `json:"reclaimable"`
}

// ScanSessionStorage runs off the launch path. A busy or unrecognized key
// is never evidence of an abandoned checkout.
func ScanSessionStorage(ctx context.Context, repos []string, reap bool) SessionStorage {
	var total SessionStorage
	scan := forkspace.NewUsageScan()
	for _, repo := range repos {
		if ctx.Err() != nil {
			break
		}
		parent, err := forkspace.OpenStateRoot(repo, "local-sessions", false)
		if err != nil {
			continue
		}
		entries, err := fs.ReadDir(parent.FS(), ".")
		if err != nil {
			parent.Close()
			continue
		}
		for _, entry := range entries {
			if ctx.Err() != nil {
				parent.Close()
				return total
			}
			if key, ok := strings.CutPrefix(entry.Name(), retiredSessionPrefix); reap && ok && entry.IsDir() && randid.IsHex(key, 32) {
				_ = parent.RemoveAll(entry.Name())
			}
			if entry.IsDir() && randid.IsHex(entry.Name(), 32) {
				total.inspect(repo, entry.Name(), scan, reap)
			}
		}
		parent.Close()
	}
	return total
}

func (total *SessionStorage) inspect(repo, key string, scan *forkspace.UsageScan, reap bool) {
	state, err := forkspace.OpenStateRoot(repo, filepath.Join("local-sessions", key), false)
	if err != nil {
		return
	}
	defer state.Close()
	lock, err := state.Open(".")
	if err != nil {
		return
	}
	defer lock.Close()
	if unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil {
		return
	}
	parent, ok := idleKey(repo, key, lock)
	if !ok {
		return
	}
	defer parent.Close()
	info, err := lock.Stat()
	if err != nil {
		return
	}
	entries, err := lock.ReadDir(-1)
	if err != nil {
		return
	}
	old := time.Since(info.ModTime()) >= 24*time.Hour
	if len(entries) == 0 {
		if old && reap {
			_ = parent.Remove(key)
		}
		return
	}
	var work, marker string
	for _, e := range entries {
		if validCheckoutName(e.Name()) && e.IsDir() {
			work = e.Name()
		}
		if strings.HasPrefix(e.Name(), ".preparing-") && e.IsDir() {
			marker = e.Name()
		}
	}
	if work == "" {
		return
	}
	dir, err := safefile.OpenDir(lock, work)
	if err != nil {
		return
	}
	defer dir.Close()
	id, err := draftIdentity(dir)
	if err != nil {
		return
	}
	var baselines []string
	abandoned := old && marker == preparingMarker(work, id)
	var records []string
	for _, e := range entries {
		switch {
		case e.IsDir() && (e.Name() == work || e.Name() == marker || e.Name() == work+"-edits"):
		case e.Type().IsRegular() && strings.HasPrefix(e.Name(), workerRecordTemp):
			records = append(records, e.Name())
		case e.Type().IsRegular() && e.Name() == workerDraftFile:
			// The first record, written just before the stop.
			r, err := readSessionRecord(state, repo, key)
			abandoned = abandoned && err == nil && r.Name == work && r.Root == id && r.firstRecord()
			records = append(records, e.Name())
		default:
			abandoned = false
		}
	}
	if abandoned {
		// Only the common baseline can precede the first writer. Never discard
		// a displaced edit, a publication journal or an unknown stage.
		stage, err := safefile.OpenDir(lock, work+"-edits")
		if err == nil {
			defer stage.Close()
			items, err := stage.ReadDir(-1)
			abandoned = err == nil && unix.Flock(int(stage.Fd()), unix.LOCK_EX|unix.LOCK_NB) == nil
			for _, item := range items {
				// A stop during its atomic write leaves the temporary name.
				abandoned = abandoned && item.Type().IsRegular() &&
					(item.Name() == "common.json" || strings.HasPrefix(item.Name(), ".common.json-"))
				baselines = append(baselines, work+"-edits/"+item.Name())
			}
			if !reap {
				_ = stage.Close()
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			abandoned = false
		}
		contents, err := fs.ReadDir(state.FS(), marker)
		abandoned = abandoned && err == nil && len(contents) == 0
	}
	if reap {
		if !abandoned {
			return
		}
		base, err := filepath.EvalSymlinks(state.Name())
		if err != nil || !gateDirectoryMatches(base, lock) || !gateDirectoryMatches(filepath.Join(base, work), dir) {
			return
		}
		// The marker goes last, so a stop here leaves the rest reclaimable.
		for _, name := range slices.Concat(records, baselines) {
			if err := state.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return
			}
		}
		if err := state.Remove(work + "-edits"); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return
		}
		if state.RemoveAll(work) == nil && state.Remove(marker) == nil {
			_ = parent.Remove(key)
		}
		return
	}
	if !abandoned {
		if r, err := readSessionRecord(state, repo, key); err == nil && r.Owner != [2]string{} {
			return
		}
	}
	// A read-only estimate must not hold a lease while walking large trees.
	if unix.Flock(int(lock.Fd()), unix.LOCK_UN) != nil {
		return
	}
	usage, err := scan.Measure(state.Name())
	if err != nil || usage.Unknown {
		return
	}
	if abandoned {
		total.Reclaimable += usage.ExclusiveBytes()
	} else {
		total.Saved += usage.ExclusiveBytes()
	}
}
