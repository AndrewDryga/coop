package acpctl

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/AndrewDryga/coop/internal/acpproxy"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/safefile"
)

// ThreadBindings is the on-disk acpproxy.BindingStore: one small JSON file per editor thread under
// dir, named by a hash of the editor id (an adapter-minted id never becomes a host path), written
// atomically at 0600 and pruned by age when the store opens. The dir sits in coop's private config
// tree, which no box mounts, so only the host ever writes a binding.
type ThreadBindings struct {
	dir string
	// Set by ServedBy: the supervisor every Save stamps on its binding, and who hears that a thread
	// moved here from another one.
	self  Supervisor
	moved func(from Supervisor)
	mu    sync.Mutex
	last  map[string]Supervisor // editor id → the other supervisor a Lookup found, until the thread is saved here
}

// Supervisor names one `coop acp` supervisor process by its pid and process start token, so a
// reused pid never reads as the same one. The zero value names none.
type Supervisor struct {
	PID   int
	Start string
}

func (v Supervisor) named() bool { return v.PID > 1 && bindingToken(v.Start, 128) }

// ServedBy names the supervisor this store saves bindings for and who to tell when a thread moves
// to it. Save stamps self on every binding. When an editor's session/load or session/resume binds
// a thread here that another supervisor last served, moved gets that supervisor: the proxy looks a
// binding up only for those two requests (acpproxy.BindingStore), so a Lookup followed by a Save is
// a reopened thread, and a thread session/new just made is saved without one and reports nothing.
// moved hears of one supervisor once for each of its threads reopened here, and a second time for
// a thread the editor loads twice at once, so it must take a repeat. It runs on the proxy's path
// and must not block. Call ServedBy before the proxy has the store.
func (s *ThreadBindings) ServedBy(self Supervisor, moved func(from Supervisor)) {
	s.self, s.moved = self, moved
}

// noteLast keeps the supervisor a looked-up binding names until the thread is saved here. This
// supervisor, or none (a binding written before bindings named one), is nobody to report.
func (s *ThreadBindings) noteLast(editorID string, last Supervisor) {
	if s.moved == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !last.named() || last == s.self {
		delete(s.last, editorID)
		return
	}
	if s.last == nil {
		s.last = map[string]Supervisor{}
	}
	s.last[editorID] = last
}

// takeLast hands over the supervisor the thread's last Lookup found, so it is reported once.
func (s *ThreadBindings) takeLast(editorID string) (Supervisor, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	from, ok := s.last[editorID]
	delete(s.last, editorID)
	return from, ok
}

// Custody is outside the binding records and never mounted. Its permanent lock serializes
// Save, Forget and pruning.
func (s *ThreadBindings) custody() string { return s.dir + ".custody" }

func (s *ThreadBindings) lock(ctx context.Context) (*os.File, error) {
	if err := config.EnsurePrivateDir(s.custody()); err != nil {
		return nil, err
	}
	path := filepath.Join(s.custody(), "lock")
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return nil, err
	}
	info, err := config.TightenReadable(f)
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || stat.Nlink != 1 || stat.Uid != uint32(os.Geteuid()) {
		_ = f.Close()
		return nil, errors.New("unsafe thread binding lock")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for {
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err == nil {
			return f, nil
		} else if !errors.Is(err, syscall.EWOULDBLOCK) {
			_ = f.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func (s *ThreadBindings) forgetFile(name string) error {
	if err := os.Remove(filepath.Join(s.dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return syncThreadDirectory(s.dir)
}

func syncThreadDirectory(path string) error {
	root, err := safefile.OpenRoot(path)
	if err != nil {
		return err
	}
	defer root.Close()
	return root.Sync()
}

// threadBindingMaxAge outlives every adapter's own transcript retention (Claude Code prunes its
// sessions after 30 days by default), so a binding is never dropped while its transcript could
// still load.
const threadBindingMaxAge = 90 * 24 * time.Hour

// Editor IDs are adapter-owned and can be several kilobytes. Keep the record bounded, but leave
// room for JSON escaping and timestamp formatting around the largest ID we support in practice.
const maxThreadBindingBytes = 8 << 10

type threadBinding struct {
	EditorID  string    `json:"editor_id"`
	Provider  string    `json:"provider"`
	AdapterID string    `json:"adapter_id"`
	Updated   time.Time `json:"updated"`
	// The supervisor that last saved the binding (ServedBy). Optional: a binding without them, or
	// with values that name no process, loads as any other and only reports no move.
	SupervisorPID   int    `json:"supervisor_pid,omitempty"`
	SupervisorStart string `json:"supervisor_start,omitempty"`
}

// OpenThreadBindings prepares dir and prunes bindings older than threadBindingMaxAge. A dir that
// cannot be created still yields a usable store: every write then fails quietly and every lookup
// misses, which is exactly the in-memory-only behaviour coop had before bindings existed.
func OpenThreadBindings(dir string) *ThreadBindings {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		acpproxy.Trace("thread bindings dir %s unavailable (%v) — reopened threads resolve by editor id only", dir, err)
	}
	pruneThreadBindings(dir, time.Now())
	return &ThreadBindings{dir: dir}
}

func (s *ThreadBindings) path(editorID string) string {
	sum := sha256.Sum256([]byte(editorID))
	return filepath.Join(s.dir, hex.EncodeToString(sum[:16])+".json")
}

// Lookup reports the binding saved for editorID, or a miss for an absent, oversized, malformed or
// mismatched entry — never an error the editor sees.
func (s *ThreadBindings) Lookup(editorID string) (acpproxy.SessionBinding, bool) {
	if s == nil || editorID == "" {
		return acpproxy.SessionBinding{}, false
	}
	f, err := os.Open(s.path(editorID))
	if err != nil {
		return acpproxy.SessionBinding{}, false
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxThreadBindingBytes+1))
	if err != nil || len(data) > maxThreadBindingBytes {
		return acpproxy.SessionBinding{}, false
	}
	var b threadBinding
	if json.Unmarshal(data, &b) != nil || b.EditorID != editorID || !bindingToken(b.Provider, 64) || !bindingToken(b.AdapterID, 256) {
		return acpproxy.SessionBinding{}, false
	}
	s.noteLast(editorID, Supervisor{PID: b.SupervisorPID, Start: b.SupervisorStart})
	return acpproxy.SessionBinding{Provider: b.Provider, AdapterID: b.AdapterID}, true
}

// Save records the binding; a write failure is traced, not surfaced — the live session is unaffected.
func (s *ThreadBindings) Save(editorID string, binding acpproxy.SessionBinding) {
	if s == nil || editorID == "" || !bindingToken(binding.Provider, 64) || !bindingToken(binding.AdapterID, 256) {
		return
	}
	// Taken before the record is rewritten: once it names this supervisor, a second load of the
	// thread looks it up, finds nobody to report and drops what the first load remembered
	// (noteLast). The thread is bound here whether or not its record reaches the disk, so the
	// report does not depend on the write. Deferred first, so it runs after the lock below is
	// released.
	if from, ok := s.takeLast(editorID); ok {
		defer s.moved(from)
	}
	lock, err := s.lock(context.Background())
	if err != nil {
		acpproxy.Trace("thread binding lock unavailable: %v", err)
		return
	}
	defer lock.Close()
	record := threadBinding{EditorID: editorID, Provider: binding.Provider, AdapterID: binding.AdapterID, Updated: time.Now().UTC()}
	if s.self.named() {
		record.SupervisorPID, record.SupervisorStart = s.self.PID, s.self.Start
	}
	data, err := json.Marshal(record)
	if err == nil && len(data) > maxThreadBindingBytes {
		acpproxy.Trace("thread binding could not be saved: serialized record exceeds %d bytes", maxThreadBindingBytes)
		return
	}
	if err == nil {
		err = config.WriteFileAtomic(s.path(editorID), data)
	}
	if err != nil {
		acpproxy.Trace("thread binding for %s could not be saved: %v", editorID, err)
	}
}

// Forget removes the binding; a thread the editor deleted must not resurrect a native session.
func (s *ThreadBindings) Forget(editorID string) {
	if s == nil || editorID == "" {
		return
	}
	s.mu.Lock()
	delete(s.last, editorID)
	s.mu.Unlock()
	lock, err := s.lock(context.Background())
	if err != nil {
		return
	}
	defer lock.Close()
	if err := s.forgetFile(filepath.Base(s.path(editorID))); err != nil {
		acpproxy.Trace("thread deletion could not be retained: %v", err)
	}
}

// bindingToken accepts the printable single-line identifiers providers and adapters mint; anything
// else came from a corrupt or foreign file and is treated as a miss.
func bindingToken(value string, max int) bool {
	if value == "" || len(value) > max {
		return false
	}
	return strings.IndexFunc(value, func(r rune) bool { return r <= ' ' || r == 0x7f }) < 0
}

// pruneThreadBindings drops binding files not written since now-threadBindingMaxAge. It runs once
// per coop acp process, so the dir stays bounded by the threads a user actually reopens.
func pruneThreadBindings(dir string, now time.Time) {
	s := &ThreadBindings{dir: dir}
	lock, err := s.lock(context.Background())
	if err != nil {
		return
	}
	defer lock.Close()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	cutoff := now.Add(-threadBindingMaxAge)
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		if info, err := entry.Info(); err == nil && info.Mode().IsRegular() && info.ModTime().Before(cutoff) {
			_ = s.forgetFile(entry.Name())
		}
	}
}

func (s *ThreadBindings) importMarker(provider string) string {
	return filepath.Join(s.custody(), "imported-"+filepath.Base(s.path(provider)))
}

// ForkImported avoids reopening an old provider home after the one-time handoff.
func (s *ThreadBindings) ForkImported(provider string) bool {
	_, err := os.Lstat(s.importMarker(provider))
	return err == nil
}

// ImportFork copies the latest adapter mapping only for conversations the
// host imported. A completed import cannot bring back a deleted thread.
// A retry after interruption never overwrites a newer mapping.
func (s *ThreadBindings) ImportFork(ctx context.Context, source string, imported map[string]map[string]bool) error {
	if source == "" || len(imported) == 0 {
		return nil
	}
	if source == s.dir {
		return errors.New("fork editor history still shares the parent bindings")
	}
	lock, err := s.lock(ctx)
	if err != nil {
		return err
	}
	defer lock.Close()
	pending := map[string]map[string]bool{}
	for provider, ids := range imported {
		if !s.ForkImported(provider) {
			pending[provider] = ids
		}
	}
	if len(pending) == 0 {
		return nil
	}
	old := &ThreadBindings{dir: source}
	reader, err := old.lock(ctx)
	if err != nil {
		return err
	}
	defer reader.Close()
	dir, err := safefile.OpenRoot(source)
	if err != nil {
		return err
	}
	defer dir.Close()
	cutoff := time.Now().Add(-threadBindingMaxAge)
	for {
		entries, err := dir.ReadDir(128)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			if !entry.Type().IsRegular() || !strings.HasSuffix(entry.Name(), ".json") {
				continue
			}
			raw, err := safefile.ReadRegular(dir, entry.Name(), maxThreadBindingBytes)
			if errors.Is(err, safefile.ErrTooLarge) || errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return err
			}
			var b threadBinding
			if json.Unmarshal(raw, &b) != nil || b.EditorID == "" || b.Updated.Before(cutoff) ||
				!bindingToken(b.Provider, 64) || !bindingToken(b.AdapterID, 256) ||
				!pending[b.Provider][b.AdapterID] || filepath.Base(old.path(b.EditorID)) != entry.Name() {
				continue
			}
			path := s.path(b.EditorID)
			if _, err := os.Lstat(path); err == nil {
				continue
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
			if err := config.WriteFileAtomic(path, raw); err != nil {
				return err
			}
		}
	}
	if err := syncThreadDirectory(s.dir); err != nil {
		return err
	}
	for provider := range pending {
		if err := config.WriteFileAtomic(s.importMarker(provider), []byte("1\n")); err != nil {
			return err
		}
	}
	return nil
}
