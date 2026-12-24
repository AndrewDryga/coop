package box

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/networkgateway"
	"github.com/AndrewDryga/coop/internal/safefile"
)

// A secret's usage on this machine: how often runs put its value on a request, how often they
// refused its decoy, and when each last happened. Runs fold their broker's counts in as they go, so
// `coop secrets` can say whether a secret is used at all. It is per machine state, beside the
// network records, and never syncs with the secrets themselves.
const (
	secretUsageFile    = "secret-usage.json"
	secretUsageVersion = 1
)

// secretUsageStore is a usage record: of secrets, or of MCP servers in the same shape (mcpUsageFile).
type secretUsageStore struct {
	Version int                  `json:"version"`
	Secrets map[string]SecretUse `json:"secrets"`
}

// SecretUse is one secret's use on this machine: requests that carried its value, refused decoys, and
// when each last happened.
type SecretUse struct {
	Uses        int64     `json:"uses"`
	Refused     int64     `json:"refused"`
	LastUse     time.Time `json:"last_use,omitzero"`
	LastRefused time.Time `json:"last_refused,omitzero"`
	// Hours is the same use by the hour it was recorded in, oldest first, for the last
	// secretUsageHours hours that had any: enough to draw use over time, and bounded.
	Hours []SecretUseHour `json:"hours,omitempty"`
}

// SecretUseHour is one hour's use of a secret; At is the start of the hour, in UTC.
type SecretUseHour struct {
	At      time.Time `json:"at"`
	Uses    int64     `json:"uses,omitempty"`
	Refused int64     `json:"refused,omitempty"`
}

// secretUsageHours is how far back the hourly record goes: seven days.
const secretUsageHours = 7 * 24

// addHour folds a run's new counts into the hour they were recorded in and drops hours past the
// record's length.
func addHour(hours []SecretUseHour, now time.Time, uses, refused int64) []SecretUseHour {
	at := now.UTC().Truncate(time.Hour)
	if n := len(hours); n > 0 && hours[n-1].At.Equal(at) {
		hours[n-1].Uses += uses
		hours[n-1].Refused += refused
	} else {
		hours = append(hours, SecretUseHour{At: at, Uses: uses, Refused: refused})
	}
	oldest := at.Add(-(secretUsageHours - 1) * time.Hour)
	for len(hours) > 0 && hours[0].At.Before(oldest) {
		hours = hours[1:]
	}
	return hours
}

func usagePath(file string) (string, error) {
	root, err := NetworkStatePath()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(root), file), nil
}

// SecretUsage returns this machine's usage per secret name; a missing or unreadable record reads as
// no use, since usage is a hint and never an authority.
func SecretUsage() map[string]SecretUse { return readUsage(secretUsageFile) }

func readUsage(file string) map[string]SecretUse {
	path, err := usagePath(file)
	if err != nil {
		return nil
	}
	var store secretUsageStore
	if ok, err := config.ReadRecord(path, &store); !ok || err != nil || store.Version != secretUsageVersion {
		return nil
	}
	return store.Secrets
}

// addUsage folds one run's new counts into the machine's record in file.
func addUsage(file string, delta map[string]SecretUse) error {
	if len(delta) == 0 {
		return nil
	}
	path, err := usagePath(file)
	if err != nil {
		return err
	}
	if err := config.EnsurePrivateDir(filepath.Dir(path)); err != nil {
		return err
	}
	return config.WithLock(path, func() error {
		var store secretUsageStore
		if ok, err := config.ReadRecord(path, &store); err != nil || !ok || store.Version != secretUsageVersion {
			store = secretUsageStore{Version: secretUsageVersion}
		}
		if store.Secrets == nil {
			store.Secrets = map[string]SecretUse{}
		}
		for name, add := range delta {
			current := store.Secrets[name]
			current.Uses += add.Uses
			current.Refused += add.Refused
			current.LastUse = later(current.LastUse, add.LastUse)
			current.LastRefused = later(current.LastRefused, add.LastRefused)
			current.Hours = addHour(current.Hours, time.Now(), add.Uses, add.Refused)
			store.Secrets[name] = current
		}
		data, err := json.MarshalIndent(store, "", "  ")
		if err != nil {
			return err
		}
		return config.WriteFileAtomic(path, append(data, '\n'))
	})
}

// forgetSecretUsage drops a removed secret's usage, so one saved again later starts at zero.
func forgetSecretUsage(name string) error {
	path, err := usagePath(secretUsageFile)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return config.WithLock(path, func() error {
		var store secretUsageStore
		if ok, err := config.ReadRecord(path, &store); err != nil || !ok || store.Secrets == nil {
			return err
		}
		if _, ok := store.Secrets[name]; !ok {
			return nil
		}
		delete(store.Secrets, name)
		data, err := json.MarshalIndent(store, "", "  ")
		if err != nil {
			return err
		}
		return config.WriteFileAtomic(path, append(data, '\n'))
	})
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// notAfter keeps a broker's time from claiming a use in the future, which no later one would replace.
func notAfter(t, now time.Time) time.Time {
	if t.After(now) {
		return now
	}
	return t
}

// maxRunUses is more requests than one run can make, so a broker's false count cannot overflow the record.
const maxRunUses = 1 << 32

// brokerUsage folds what one broker counts in a run into this machine's record. The broker writes its
// counts to dir from another user, so nothing there is trusted beyond a growing number per name the
// run gave it. A nil one counts nothing.
type brokerUsage struct {
	file   string            // the record: secretUsageFile or mcpUsageFile
	runID  string            // the broker's, which its counts must carry
	dir    string            // where the broker writes them
	names  map[string]string // each name the broker counts, and what the record calls it
	mu     sync.Mutex
	merged map[string]networkgateway.SecretUsage // what this run already added
}

// brokerUsageFolder makes a folder only the broker's mount reaches: the broker runs as another user,
// so it is open to every user, inside parent, which only this user can enter. Nothing limits what a
// broker writes there; that is accepted, since a broker is co:op's own code and holds more than disk space.
func brokerUsageFolder(parent, name string) (string, error) {
	dir := filepath.Join(parent, name)
	if err := os.Mkdir(dir, 0o777); err != nil {
		return "", err
	}
	return dir, os.Chmod(dir, 0o777) // whatever the umask
}

// follow folds the counts in every few seconds until ctx ends, so a watcher sees a use soon after it
// happens. The caller merges once more after the broker's last write.
func (u *brokerUsage) follow(ctx context.Context) {
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			u.merge()
		}
	}
}

// merge adds what the broker counted since the last merge. Its file only grows within a run, so the
// difference from the counts already merged is new use. With no new use it writes nothing.
func (u *brokerUsage) merge() {
	if u == nil {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	root, err := safefile.OpenRoot(u.dir)
	if err != nil {
		return
	}
	defer root.Close()
	data, err := safefile.ReadRegular(root, networkgateway.NativeUsageFile, 1<<20)
	if err != nil {
		return
	}
	var usage networkgateway.NativeSecretUsage
	if json.Unmarshal(data, &usage) != nil || usage.Version != 1 || usage.RunID != u.runID {
		return
	}
	if u.merged == nil {
		u.merged = map[string]networkgateway.SecretUsage{}
	}
	now := time.Now()
	delta := map[string]SecretUse{}
	counted := map[string]networkgateway.SecretUsage{}
	for name, recorded := range u.names {
		total, before := usage.Secrets[name], u.merged[name]
		if total.Uses < before.Uses || total.Refused < before.Refused || total.Uses > maxRunUses || total.Refused > maxRunUses {
			continue // not this run's growing count
		}
		if add := (SecretUse{Uses: total.Uses - before.Uses, Refused: total.Refused - before.Refused,
			LastUse: notAfter(total.LastUse, now), LastRefused: notAfter(total.LastRefused, now)}); add.Uses != 0 || add.Refused != 0 {
			delta[recorded], counted[name] = add, total
		}
	}
	if addUsage(u.file, delta) != nil {
		return
	}
	maps.Copy(u.merged, counted)
}
