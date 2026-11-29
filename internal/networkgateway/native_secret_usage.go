package networkgateway

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

// The broker counts, per secret, the requests it put the value on and the ones it refused a decoy
// on, and writes them for the host to fold into `coop secrets`. Counting never holds up a request:
// the file is best effort, written by one goroutine at most ten times a second and once at close.
const (
	NativeUsageDirectory = "/run/coop-native-usage"
	NativeUsageFile      = "usage.json"
	nativeUsageVersion   = 1
)

// SecretUsage is one secret's counts in one run.
type SecretUsage struct {
	Uses, Refused        int64
	LastUse, LastRefused time.Time `json:",omitzero"`
}

// NativeSecretUsage is the run's usage document; the counts only ever grow within a run.
type NativeSecretUsage struct {
	Version int
	RunID   string
	Secrets map[string]SecretUsage
}

// trackUsage starts writing the run's counts to dir; an empty dir keeps them in memory only.
func (b *secretBroker) trackUsage(runID, dir string) {
	b.mu.Lock()
	b.usage = map[string]*SecretUsage{}
	for _, secret := range b.secrets {
		b.usage[secret.name] = &SecretUsage{}
	}
	b.mu.Unlock()
	if dir == "" {
		return
	}
	b.usageChanged = make(chan struct{}, 1)
	b.workers.Go(func() {
		for {
			select {
			case <-b.ctx.Done():
				b.writeUsage(runID, dir)
				return
			case <-b.usageChanged:
				b.writeUsage(runID, dir)
				select {
				case <-b.ctx.Done():
				case <-time.After(100 * time.Millisecond):
				}
			}
		}
	})
}

// counted records one use or refusal of each named secret.
func (b *secretBroker) counted(refused bool, secrets ...*runSecret) {
	if len(secrets) == 0 {
		return
	}
	now := time.Now().UTC()
	b.mu.Lock()
	for _, secret := range secrets {
		usage := b.usage[secret.name]
		if usage == nil {
			continue
		}
		if refused {
			usage.Refused++
			usage.LastRefused = now
		} else {
			usage.Uses++
			usage.LastUse = now
		}
	}
	b.mu.Unlock()
	if b.usageChanged != nil {
		select {
		case b.usageChanged <- struct{}{}:
		default:
		}
	}
}

func (b *secretBroker) writeUsage(runID, dir string) {
	document := NativeSecretUsage{Version: nativeUsageVersion, RunID: runID, Secrets: map[string]SecretUsage{}}
	b.mu.Lock()
	for name, usage := range b.usage {
		document.Secrets[name] = *usage
	}
	b.mu.Unlock()
	data, err := json.Marshal(document)
	if err != nil {
		return
	}
	temp, err := os.CreateTemp(dir, ".usage-*")
	if err != nil {
		return
	}
	_, writeErr := temp.Write(data)
	// The broker runs as its own user; on a native Linux host the run's own user must still read the
	// counts, which name no secret value.
	chmodErr := temp.Chmod(0o644)
	closeErr := temp.Close()
	if writeErr != nil || chmodErr != nil || closeErr != nil || os.Rename(temp.Name(), filepath.Join(dir, NativeUsageFile)) != nil {
		_ = os.Remove(temp.Name())
	}
}
