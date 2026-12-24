package acpctl

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/acpproxy"
)

func TestThreadBindingsRoundTrip(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "acp-threads")
	s := OpenThreadBindings(dir)
	if _, ok := s.Lookup("S1"); ok {
		t.Fatal("empty store reported a binding")
	}
	s.Save("S1", acpproxy.SessionBinding{Provider: "claude", AdapterID: "N1"})
	got, ok := s.Lookup("S1")
	if !ok || got != (acpproxy.SessionBinding{Provider: "claude", AdapterID: "N1"}) {
		t.Fatalf("Lookup after Save = %+v, %v", got, ok)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("store dir entries = %v, %v; want exactly one binding file", entries, err)
	}
	if !regexp.MustCompile(`^[0-9a-f]{32}\.json$`).MatchString(entries[0].Name()) {
		t.Fatalf("binding file %q is not a hashed name", entries[0].Name())
	}
	if info, err := entries[0].Info(); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("binding file mode = %v, %v; want 0600", info.Mode(), err)
	}
	s.Forget("S1")
	if _, ok := s.Lookup("S1"); ok {
		t.Fatal("Forget left the binding readable")
	}
	var none *ThreadBindings
	none.Save("S1", acpproxy.SessionBinding{Provider: "claude", AdapterID: "N1"})
	none.Forget("S1")
	if _, ok := none.Lookup("S1"); ok {
		t.Fatal("nil store reported a binding")
	}
}

// servedStore opens the store at dir as supervisor self and records every move it is told of.
func servedStore(dir string, self Supervisor) (*ThreadBindings, *[]Supervisor) {
	moved := &[]Supervisor{}
	s := OpenThreadBindings(dir)
	s.ServedBy(self, func(from Supervisor) { *moved = append(*moved, from) })
	return s, moved
}

// A binding names the supervisor that last saved it. A supervisor that looks a thread up, as an
// editor's session/load makes it, and then saves it hears once who served the thread before. A
// thread saved with no lookup, as session/new saves one, reports nobody, even over another
// supervisor's binding, and neither does a lookup whose load never bound the thread.
func TestThreadBindingsReportTheSupervisorAThreadMovedFrom(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "acp-threads")
	binding := acpproxy.SessionBinding{Provider: "claude", AdapterID: "N1"}
	first := Supervisor{PID: 4242, Start: "darwin-kinfo-v1:1:1"}
	second := Supervisor{PID: 4343, Start: "darwin-kinfo-v1:2:2"}
	third := Supervisor{PID: 4242, Start: "darwin-kinfo-v1:3:3"} // the first one's pid, reused

	old, oldMoved := servedStore(dir, first)
	for _, id := range []string{"S1", "S2", "S3", "S4"} {
		old.Save(id, binding)
	}
	old.Lookup("S1") // its own thread, closed and loaded again
	old.Save("S1", binding)
	if len(*oldMoved) != 0 {
		t.Fatalf("a supervisor was told its own threads moved: %v", *oldMoved)
	}

	next, moved := servedStore(dir, second)
	next.Save("new", binding)
	next.Save("S2", binding)
	if len(*moved) != 0 {
		t.Fatalf("a save with no lookup reported %v; only a reopened thread moves", *moved)
	}
	if got, ok := next.Lookup("S1"); !ok || got != binding {
		t.Fatalf("Lookup of the first supervisor's thread = %+v, %v", got, ok)
	}
	next.Lookup("S3") // a load the adapter then refuses: the thread is never saved here
	if len(*moved) != 0 {
		t.Fatalf("a lookup alone reported %v; the thread is not bound here until it is saved", *moved)
	}
	next.Save("S1", binding)
	if len(*moved) != 1 || (*moved)[0] != first {
		t.Fatalf("reopening the first supervisor's thread reported %v, want %v once", *moved, first)
	}
	// The binding now names this supervisor: its later saves and reloads report nothing more.
	next.Save("S1", binding)
	next.Lookup("S1")
	next.Save("S1", binding)
	next.Lookup("S3")
	next.Forget("S3") // the editor deleted the thread it could not load
	next.Save("S3", binding)
	if len(*moved) != 1 {
		t.Fatalf("moves after the thread was bound here = %v, want the one report", *moved)
	}

	last, lastMoved := servedStore(dir, third)
	last.Lookup("S1")
	last.Save("S1", binding)
	if len(*lastMoved) != 1 || (*lastMoved)[0] != second {
		t.Fatalf("the next supervisor heard %v, want the one that served the thread last, %v", *lastMoved, second)
	}
	// The first supervisor's pid alone does not make this one the same process.
	last.Lookup("S4")
	last.Save("S4", binding)
	if len(*lastMoved) != 2 || (*lastMoved)[1] != first {
		t.Fatalf("a thread of the process that had this pid before reported %v, want %v", *lastMoved, first)
	}
}

// The editor loads one thread twice at once. The first load's save has rewritten the binding, which
// now names this supervisor, when the second load looks it up: that lookup finds nobody to report
// and drops what the first one remembered. The save took its supervisor before it wrote, so the
// move is still reported, once.
func TestThreadBindingsReportAMoveASecondLoadLooksUpDuringTheSave(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "acp-threads")
	binding := acpproxy.SessionBinding{Provider: "claude", AdapterID: "N1"}
	first := Supervisor{PID: 4242, Start: "darwin-kinfo-v1:1:1"}
	second := Supervisor{PID: 4343, Start: "darwin-kinfo-v1:2:2"}
	old, _ := servedStore(dir, first)
	old.Save("S1", binding)

	next, moved := servedStore(dir, second)
	next.Lookup("S1") // the first load
	// Hold the first load's save at its lock: it has started, and has reported nothing yet.
	held, err := next.lock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	saved := make(chan struct{})
	go func() {
		defer close(saved)
		next.Save("S1", binding)
	}()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		next.mu.Lock()
		_, remembered := next.last["S1"]
		next.mu.Unlock()
		if !remembered {
			break // the save has taken it
		}
	}
	// The record as that save's rename leaves it, written here because the save is held.
	renamed := `{"editor_id":"S1","provider":"claude","adapter_id":"N1","updated":"2026-11-28T00:00:00Z","supervisor_pid":4343,"supervisor_start":"darwin-kinfo-v1:2:2"}`
	if err := os.WriteFile(next.path("S1"), []byte(renamed), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, ok := next.Lookup("S1"); !ok || got != binding { // the second load
		t.Fatalf("the second load's Lookup = %+v, %v", got, ok)
	}
	if err := held.Close(); err != nil {
		t.Fatal(err)
	}
	<-saved
	next.Save("S1", binding) // the second load's save
	if len(*moved) != 1 || (*moved)[0] != first {
		t.Fatalf("a thread loaded twice at once reported %v, want %v once", *moved, first)
	}
}

// A binding written before bindings named a supervisor, or by a Coop that does not know the
// fields, loads as it always did and reports no move; so does one whose fields name no process.
// The next save names the supervisor, and a store that serves as none writes the old shape.
func TestThreadBindingsWithoutASupervisorLoadAsBefore(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "acp-threads")
	binding := acpproxy.SessionBinding{Provider: "claude", AdapterID: "N1"}
	self := Supervisor{PID: 4242, Start: "darwin-kinfo-v1:1:1"}
	s, moved := servedStore(dir, self)
	for name, body := range map[string]string{
		"old":        `{"editor_id":"S1","provider":"claude","adapter_id":"N1","updated":"2026-11-01T00:00:00Z"}`,
		"no process": `{"editor_id":"S1","provider":"claude","adapter_id":"N1","supervisor_pid":1,"supervisor_start":"darwin-kinfo-v1:1:1"}`,
		"no token":   `{"editor_id":"S1","provider":"claude","adapter_id":"N1","supervisor_pid":4343}`,
		"bad token":  `{"editor_id":"S1","provider":"claude","adapter_id":"N1","supervisor_pid":4343,"supervisor_start":"two words"}`,
	} {
		if err := os.WriteFile(s.path("S1"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if got, ok := s.Lookup("S1"); !ok || got != binding {
			t.Fatalf("%s: Lookup = %+v, %v; want the binding as before", name, got, ok)
		}
		s.Save("S1", binding)
		if len(*moved) != 0 {
			t.Fatalf("%s: a binding that names no supervisor reported %v", name, *moved)
		}
		if saved, err := os.ReadFile(s.path("S1")); err != nil || !strings.Contains(string(saved), `"supervisor_pid":4242,"supervisor_start":"darwin-kinfo-v1:1:1"`) {
			t.Fatalf("%s: the save did not name its supervisor: %s, %v", name, saved, err)
		}
	}
	// A Coop that does not know the fields rewrites the binding without them: the thread still
	// loads, and the next supervisor only hears of no move.
	OpenThreadBindings(dir).Save("S1", binding)
	if saved, err := os.ReadFile(s.path("S1")); err != nil || strings.Contains(string(saved), "supervisor") {
		t.Fatalf("a store serving as no supervisor wrote %s, %v", saved, err)
	}
	next, nextMoved := servedStore(dir, Supervisor{PID: 4343, Start: "darwin-kinfo-v1:2:2"})
	if got, ok := next.Lookup("S1"); !ok || got != binding {
		t.Fatalf("Lookup after the older rewrite = %+v, %v", got, ok)
	}
	next.Save("S1", binding)
	if len(*nextMoved) != 0 {
		t.Fatalf("a binding rewritten without a supervisor reported %v", *nextMoved)
	}
}

// An adapter mints the editor id inside the box, so it never becomes a host path.
func TestThreadBindingsHashEditorIDs(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "acp-threads")
	s := OpenThreadBindings(dir)
	for _, id := range []string{"../../escape", "/abs/path", "a/b", strings.Repeat("x", 4000)} {
		s.Save(id, acpproxy.SessionBinding{Provider: "claude", AdapterID: "N1"})
		if _, ok := s.Lookup(id); !ok {
			t.Fatalf("binding for %q not readable back", id)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 4 {
		t.Fatalf("store dir entries = %d, %v; want the four bindings inside the store dir", len(entries), err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(dir), "escape")); !os.IsNotExist(err) {
		t.Fatal("a binding escaped the store dir")
	}
}

func TestThreadBindingsRejectUnusableEntries(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "acp-threads")
	s := OpenThreadBindings(dir)
	cases := map[string]string{
		"garbage":     "not json",
		"foreign":     `{"editor_id":"S2","provider":"claude","adapter_id":"N1"}`,
		"noProvider":  `{"editor_id":"S1","provider":"","adapter_id":"N1"}`,
		"spaceyID":    `{"editor_id":"S1","provider":"claude","adapter_id":"N1 --evil"}`,
		"oversized":   `{"editor_id":"S1","provider":"claude","adapter_id":"` + strings.Repeat("n", maxThreadBindingBytes) + `"}`,
		"controlChar": "{\"editor_id\":\"S1\",\"provider\":\"cla\\u0001ude\",\"adapter_id\":\"N1\"}",
	}
	for name, body := range cases {
		if err := os.WriteFile(s.path("S1"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if got, ok := s.Lookup("S1"); ok {
			t.Fatalf("%s: unusable entry was accepted as %+v", name, got)
		}
	}
	// Save refuses the same shapes instead of persisting them.
	s.Save("S1", acpproxy.SessionBinding{Provider: "claude", AdapterID: "N1\n"})
	s.Save("S1", acpproxy.SessionBinding{Provider: "", AdapterID: "N1"})
	if _, ok := s.Lookup("S1"); ok {
		t.Fatal("Save persisted an unusable binding")
	}

	// Save must not create a record that Lookup is guaranteed to reject. The adapter owns this ID,
	// so bound the serialized record rather than relying on a particular timestamp width.
	tooLarge := strings.Repeat("x", maxThreadBindingBytes)
	s.Save(tooLarge, acpproxy.SessionBinding{Provider: "claude", AdapterID: "N1"})
	if _, err := os.Stat(s.path(tooLarge)); !os.IsNotExist(err) {
		t.Fatalf("oversized Save left a binding file: %v", err)
	}
}

func TestThreadBindingsPruneStaleEntries(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "acp-threads")
	s := OpenThreadBindings(dir)
	s.Save("old", acpproxy.SessionBinding{Provider: "claude", AdapterID: "N1"})
	s.Save("fresh", acpproxy.SessionBinding{Provider: "claude", AdapterID: "N2"})
	stale := time.Now().Add(-threadBindingMaxAge - time.Hour)
	if err := os.Chtimes(s.path("old"), stale, stale); err != nil {
		t.Fatal(err)
	}
	reopened := OpenThreadBindings(dir)
	if _, ok := reopened.Lookup("old"); ok {
		t.Fatal("a binding older than the retention window survived reopen")
	}
	if _, ok := reopened.Lookup("fresh"); !ok {
		t.Fatal("prune removed a fresh binding")
	}
}

// A sync service brings the lock back group- and world-readable. The store makes it owner-only and
// works; a lock another user could write is still refused.
func TestThreadBindingsLockSurvivesASyncedMode(t *testing.T) {
	s := &ThreadBindings{dir: filepath.Join(t.TempDir(), "bindings")}
	f, err := s.lock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	lock := filepath.Join(s.custody(), "lock")
	if err := os.Chmod(lock, 0o644); err != nil {
		t.Fatal(err)
	}
	f, err = s.lock(context.Background())
	if err != nil {
		t.Fatalf("a synced 0644 lock = %v", err)
	}
	_ = f.Close()
	if info, _ := os.Stat(lock); info.Mode().Perm() != 0o600 {
		t.Errorf("lock mode = %o", info.Mode().Perm())
	}
	if err := os.Chmod(lock, 0o666); err != nil {
		t.Fatal(err)
	}
	if f, err := s.lock(context.Background()); err == nil {
		_ = f.Close()
		t.Error("a lock others can write was accepted")
	}
}

func TestThreadBindingsImportForkOnce(t *testing.T) {
	src, dst := OpenThreadBindings(t.TempDir()), OpenThreadBindings(t.TempDir())
	want := acpproxy.SessionBinding{Provider: "codex", AdapterID: "latest"}
	other := acpproxy.SessionBinding{Provider: "claude", AdapterID: "latest"}
	src.Save("continued", want)
	src.Save("changed", want)
	src.Save("foreign", other)
	src.Save("unrelated", acpproxy.SessionBinding{Provider: "codex", AdapterID: "different"})
	dst.Save("changed", other)
	copied := map[string]map[string]bool{"codex": {"latest": true}}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := dst.ImportFork(ctx, src.dir, copied); err == nil {
		t.Fatal("completed interrupted import")
	}
	if err := dst.ImportFork(t.Context(), src.dir, copied); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]acpproxy.SessionBinding{"continued": want, "changed": other} {
		if got, ok := dst.Lookup(k); !ok || got != v {
			t.Fatalf("%s: %v, %v", k, got, ok)
		}
	}
	for _, k := range []string{"foreign", "unrelated"} {
		if _, ok := dst.Lookup(k); ok {
			t.Fatalf("imported %s", k)
		}
	}
	dst.Forget("continued")
	dst = OpenThreadBindings(dst.dir)
	if err := dst.ImportFork(t.Context(), src.dir, copied); err != nil {
		t.Fatal(err)
	}
	if _, ok := dst.Lookup("continued"); ok {
		t.Fatal("reimported deleted thread")
	}
	if got, ok := src.Lookup("continued"); !ok || got != want {
		t.Fatal("source changed")
	}
}
