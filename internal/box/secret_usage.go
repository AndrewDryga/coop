package box

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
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

func secretUsagePath() (string, error) {
	root, err := NetworkStatePath()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(root), secretUsageFile), nil
}

// SecretUsage returns this machine's usage per secret name; a missing or unreadable record reads as
// no use, since usage is a hint and never an authority.
func SecretUsage() map[string]SecretUse {
	path, err := secretUsagePath()
	if err != nil {
		return nil
	}
	var store secretUsageStore
	if ok, err := config.ReadRecord(path, &store); !ok || err != nil || store.Version != secretUsageVersion {
		return nil
	}
	return store.Secrets
}

// addSecretUsage folds one run's new counts into the machine's usage.
func addSecretUsage(delta map[string]SecretUse) error {
	if len(delta) == 0 {
		return nil
	}
	path, err := secretUsagePath()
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
	path, err := secretUsagePath()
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

// followUsage folds the broker's counts in every few seconds while the run lasts, so a watcher sees
// a use soon after it happens; close folds the last ones. A tick with no new use writes nothing.
func (r *nativeRun) followUsage(ctx context.Context) {
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.mergeUsage()
		}
	}
}

// mergeUsage adds what the broker counted since the last merge. The broker's file only grows within
// a run, so the difference from the counts already merged is this run's new use.
func (r *nativeRun) mergeUsage() {
	r.usageMu.Lock()
	defer r.usageMu.Unlock()
	root, err := safefile.OpenRoot(r.usageDir)
	if err != nil {
		return
	}
	defer root.Close()
	data, err := safefile.ReadRegular(root, networkgateway.NativeUsageFile, 1<<20)
	if err != nil {
		return
	}
	var usage networkgateway.NativeSecretUsage
	if json.Unmarshal(data, &usage) != nil || usage.Version != 1 || usage.RunID != r.runID {
		return
	}
	if r.merged == nil {
		r.merged = map[string]networkgateway.SecretUsage{}
	}
	delta := map[string]SecretUse{}
	for _, secret := range r.secrets {
		now, before := usage.Secrets[secret.name], r.merged[secret.name]
		if now.Uses < before.Uses || now.Refused < before.Refused {
			continue // not this run's growing count
		}
		if add := (SecretUse{Uses: now.Uses - before.Uses, Refused: now.Refused - before.Refused,
			LastUse: now.LastUse, LastRefused: now.LastRefused}); add.Uses != 0 || add.Refused != 0 {
			delta[secret.name] = add
		}
	}
	if addSecretUsage(delta) != nil {
		return
	}
	for name := range delta {
		r.merged[name] = usage.Secrets[name]
	}
}
