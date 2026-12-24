package networkgateway

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// A broker counts, per secret or MCP server, the requests it carried and the ones it refused, and
// writes them for the host to fold into the machine's record. Counting never holds up a request:
// the file is best effort, written by one goroutine at most ten times a second and once at close.
const (
	NativeUsageDirectory = "/run/coop-native-usage"
	MCPUsageDirectory    = "/run/coop-mcp-usage"
	NativeUsageFile      = "usage.json"
	nativeUsageVersion   = 1
)

// SecretUsage is one secret's or MCP route's counts in one run.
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

// usageCounter is one broker's counts. A nil counter counts nothing.
type usageCounter struct {
	runID   string
	mu      sync.Mutex
	counts  map[string]*SecretUsage
	changed chan struct{}
}

func newUsageCounter(runID string, names []string) *usageCounter {
	c := &usageCounter{runID: runID, counts: map[string]*SecretUsage{}, changed: make(chan struct{}, 1)}
	for _, name := range names {
		c.counts[name] = &SecretUsage{}
	}
	return c
}

// count records one use or refusal of each name the counter has.
func (c *usageCounter) count(refused bool, names ...string) {
	if c == nil || len(names) == 0 {
		return
	}
	now := time.Now().UTC()
	c.mu.Lock()
	for _, name := range names {
		usage := c.counts[name]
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
	c.mu.Unlock()
	select {
	case c.changed <- struct{}{}:
	default:
	}
}

// follow writes the counts to dir as they change until ctx ends, and once more then.
func (c *usageCounter) follow(ctx context.Context, dir string) {
	for {
		select {
		case <-ctx.Done():
			c.write(dir)
			return
		case <-c.changed:
			c.write(dir)
			select {
			case <-ctx.Done():
			case <-time.After(100 * time.Millisecond):
			}
		}
	}
}

func (c *usageCounter) write(dir string) {
	document := NativeSecretUsage{Version: nativeUsageVersion, RunID: c.runID, Secrets: map[string]SecretUsage{}}
	c.mu.Lock()
	for name, usage := range c.counts {
		document.Secrets[name] = *usage
	}
	c.mu.Unlock()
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

// trackUsage starts writing the run's counts to dir; an empty dir keeps them in memory only.
func (b *secretBroker) trackUsage(runID, dir string) {
	names := make([]string, 0, len(b.secrets))
	for _, secret := range b.secrets {
		names = append(names, secret.name)
	}
	counter := newUsageCounter(runID, names)
	b.usage.Store(counter)
	if dir != "" {
		b.workers.Go(func() { counter.follow(b.ctx, dir) })
	}
}

// counted records one use or refusal of each named secret.
func (b *secretBroker) counted(refused bool, secrets ...*runSecret) {
	names := make([]string, len(secrets))
	for i, secret := range secrets {
		names[i] = secret.name
	}
	b.usage.Load().count(refused, names...)
}

// countMCP gives every MCP route of brokers one counter, and returns what writes it to dir until its
// context ends. It is called before any of them serves, and returns nil with no MCP route.
func countMCP(runID, dir string, brokers []*credentialBroker) func(context.Context) {
	var names []string
	for _, b := range brokers {
		if b.route.Kind == CredentialBrokerMCP || b.route.Kind == CredentialBrokerMCPSSE {
			names = append(names, b.route.Name)
		}
	}
	if len(names) == 0 || dir == "" {
		return nil
	}
	counter := newUsageCounter(runID, names)
	for _, b := range brokers {
		b.usage = counter // a provider's route is not one of its names, so it counts nothing
	}
	return func(ctx context.Context) { counter.follow(ctx, dir) }
}
