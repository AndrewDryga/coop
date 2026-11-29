package acpproxy

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/safetext"
)

// ACP wire tracing — an opt-in diagnostic for when an editor's ACP session misbehaves (a lost
// session, a bad switch, an unexpected restart). It is OFF by default and costs nothing then.
//
// Turn it on either way:
//   - set COOP_ACP_TRACE (to any non-empty value) in the agent server's env, or
//   - create the sentinel file <config>/acp-debug  (e.g. ~/.config/coop/acp-debug).
//
// Then every `coop acp` process appends the editor↔box wire, plus restart/spawn events, to
// <state>/acp-trace-<pid>.log. The sentinel is re-checked while tracing is off (throttled to once a
// second), so you can switch tracing ON for an ALREADY-running server — Zed keeps one coop process
// alive across threads — without restarting it; `rm` the sentinel to stop new processes tracing.
//
// The log is bounded: each file rotates to a single .log.1 backup once it passes traceMaxBytes
// (≈2×traceMaxBytes per server), and on startup old logs from past processes are pruned to the newest
// traceKeepFiles (a still-running server's log is never pruned). MCP env/header values are redacted,
// but prompts, tool output and file contents remain: treat the log as sensitive and don't share it raw.

const (
	traceEnvVar     = "COOP_ACP_TRACE"
	traceSentinel   = "acp-debug" // <config>/acp-debug toggles tracing on
	traceMaxLineLen = 2000        // cap a wire line (ACP carries file contents) so the log stays readable
)

// Vars, not consts, so tests can shrink them.
var (
	traceMaxBytes  int64 = 25 << 20 // rotate a trace file to .log.1 once it passes this (~2x this per server)
	traceKeepFiles       = 5        // on startup, keep this many newest acp-trace logs (plus any still-running)
)

var (
	traceMu      sync.Mutex
	traceOut     io.Writer // the open log, set once tracing turns on
	traceWritten int64     // bytes in the current (unrotated) file, for the size cap
	traceGaveUp  bool      // enabled but the log couldn't be opened — stop retrying
	traceLastAt  time.Time // last gate check while off, to throttle the sentinel stat
)

// traceLog returns the trace destination, or nil when tracing is off. Caller must hold traceMu.
func traceLog() io.Writer {
	if traceOut != nil || traceGaveUp {
		return traceOut
	}
	now := time.Now()
	if !traceLastAt.IsZero() && now.Sub(traceLastAt) < time.Second {
		return nil // checked recently, still off — don't stat the sentinel on every wire line
	}
	traceLastAt = now
	if os.Getenv(traceEnvVar) == "" && !traceSentinelExists() {
		return nil
	}
	path := tracePath()
	_ = os.MkdirAll(filepath.Dir(path), 0o755) // config dir normally exists; create it if not
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		traceWarn(path, "could not be opened", err)
		traceGaveUp = true
		return nil
	}
	if err := f.Chmod(0o600); err != nil { // also tighten logs created by older Coop versions
		_ = f.Close()
		traceWarn(path, "could not be protected", err)
		traceGaveUp = true
		return nil
	}
	fmt.Fprintf(os.Stderr, "Recording an ACP trace\n  %s\n", path)
	traceOut = f
	if fi, err := f.Stat(); err == nil {
		traceWritten = fi.Size() // account for anything already there (re-opened same-pid file)
	}
	pruneOldTraces(path) // once per process: bound the number of leftover logs
	return f
}

// writeLocked appends one line (no trailing newline) to the trace, rotating to .log.1 first if the
// line would push the current file past the cap. Caller holds traceMu and has confirmed tracing is on.
// Much of what is traced was written by a box, and a trace is read with cat and tail, so it is cleaned
// here, where every call passes.
func writeLocked(s string) {
	line := []byte(Visible(s) + "\n")
	w := traceOut
	if traceWritten+int64(len(line)) > traceMaxBytes {
		if w = rotateLocked(); w == nil {
			return
		}
	}
	n, _ := w.Write(line)
	traceWritten += int64(n)
}

// Visible shows each character that would act on a terminal, break the line, turn the text around or
// draw as nothing (safetext.Hidden) as its code, the way the terminal output shows them, so that text a
// box chose stays on its line and cannot pass for other text.
func Visible(s string) string {
	var b strings.Builder
	previous := rune(-1)
	for _, r := range s {
		switch hidden := safetext.Hidden(previous, r); {
		case !hidden:
			b.WriteRune(r)
		case r > 0xFFFF:
			fmt.Fprintf(&b, "%cU%08X", 92, r)
		default:
			fmt.Fprintf(&b, "%cu%04X", 92, r)
		}
		previous = r
	}
	return b.String()
}

// rotateLocked renames the current log to <path>.1 (replacing any prior backup) and reopens a fresh
// one, so a long-lived server's trace never exceeds ~2×traceMaxBytes. Caller holds traceMu.
func rotateLocked() io.Writer {
	f, ok := traceOut.(*os.File)
	if !ok {
		return traceOut // not a real file (shouldn't happen) — skip rotation
	}
	path := f.Name()
	_ = f.Close()
	_ = os.Rename(path, path+".1")
	nf, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		traceWarn(path, "could not be reopened after rotation", err)
		traceOut, traceGaveUp = nil, true
		return nil
	}
	if err := nf.Chmod(0o600); err != nil {
		_ = nf.Close()
		traceWarn(path, "could not be protected after rotation", err)
		traceOut, traceGaveUp = nil, true
		return nil
	}
	traceOut, traceWritten = nf, 0
	return nf
}

// pruneOldTraces bounds the directory: keep our own new log plus the newest traceKeepFiles-1 others,
// deleting older ones (and their .1). A log whose pid is still running is never deleted.
func pruneOldTraces(keep string) {
	dir := traceLogDir()
	if dir == "" {
		return
	}
	matches, _ := filepath.Glob(filepath.Join(dir, "acp-trace-*.log"))
	backups, _ := filepath.Glob(filepath.Join(dir, "acp-trace-*.log.1"))
	for _, backup := range backups {
		secureRetainedTrace(backup)
		base := strings.TrimSuffix(backup, ".1")
		if _, err := os.Stat(base); errors.Is(err, os.ErrNotExist) {
			if pid := tracePID(backup); pid <= 0 || !pidAlive(pid) {
				_ = os.Remove(backup)
			}
		}
	}
	type ent struct {
		path string
		mod  time.Time
		pid  int
	}
	var ents []ent
	for _, m := range matches {
		secureRetainedTrace(m)
		secureRetainedTrace(m + ".1")
		fi, err := os.Stat(m)
		if err != nil {
			continue
		}
		ents = append(ents, ent{m, fi.ModTime(), tracePID(m)})
	}
	sort.Slice(ents, func(i, j int) bool { return ents[i].mod.After(ents[j].mod) })
	kept := 1 // our own new log
	for _, e := range ents {
		if e.path == keep || (e.pid > 0 && pidAlive(e.pid)) {
			continue // never prune our log or a still-running server's
		}
		if kept < traceKeepFiles {
			kept++
			continue
		}
		_ = os.Remove(e.path)
		_ = os.Remove(e.path + ".1")
	}
}

// secureRetainedTrace tightens traces written by older Coop versions. If an existing trace cannot
// be secured, remove it: retaining a readable protocol transcript is worse than losing old debug data.
func secureRetainedTrace(path string) {
	if err := os.Chmod(path, 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
		_ = os.Remove(path)
	}
}

// tracePID extracts <pid> from an acp-trace-<pid>.log path, or 0 if it doesn't parse.
func tracePID(path string) int {
	name := strings.TrimSuffix(filepath.Base(path), ".1")
	name = strings.TrimSuffix(strings.TrimPrefix(name, "acp-trace-"), ".log")
	n, err := strconv.Atoi(name)
	if err != nil {
		return 0
	}
	return n
}

// pidAlive reports whether a process with pid exists (signal 0 probes without delivering a signal).
func pidAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM) // EPERM: exists but not ours to signal
}

// traceLogDir is this machine's Coop folder. A trace can hold prompts and file contents, and a settings
// folder may sync. Empty when it cannot be resolved.
func traceLogDir() string { return config.LocalRoot() }

// traceConfigDir is coop's config root, where the acp-debug switch lives. Empty when it cannot be
// resolved, which includes a test binary that named no config home of its own.
func traceConfigDir() string {
	dir, err := config.RootDir()
	if err != nil {
		return ""
	}
	return dir
}

func traceSentinelExists() bool {
	dir := traceConfigDir()
	if dir == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(dir, traceSentinel))
	return err == nil
}

// tracePath is <state>/acp-trace-<pid>.log — per-pid so concurrent `coop acp` servers (a claude, a
// codex, …) don't interleave into one file. Falls back to the temp dir if config can't be resolved.
func tracePath() string {
	dir := traceLogDir()
	if dir == "" {
		dir = os.TempDir()
	}
	return filepath.Join(dir, fmt.Sprintf("acp-trace-%d.log", os.Getpid()))
}

// Trace records a formatted diagnostic event (a restart, a box spawn). Exported so the CLI factory
// can note which credential/preset each (re)spawn runs on. A no-op when tracing is off.
func Trace(format string, args ...any) {
	traceMu.Lock()
	defer traceMu.Unlock()
	if traceLog() == nil {
		return
	}
	writeLocked(fmt.Sprintf("%s | %s", time.Now().Format("15:04:05.000"), fmt.Sprintf(format, args...)))
}

// traceLine records one wire line with a direction tag, dropping the trailing newline and capping
// very long lines (file contents / prompts) so the log stays readable.
func traceLine(tag string, line []byte) {
	traceMu.Lock()
	defer traceMu.Unlock()
	if traceLog() == nil {
		return
	}
	s := redactTraceMCP(line)
	if n := len(s); n > 0 && s[n-1] == '\n' {
		s = s[:n-1]
	}
	ts := time.Now().Format("15:04:05.000")
	if len(s) > traceMaxLineLen {
		writeLocked(fmt.Sprintf("%s | %s %s…(%d bytes)", ts, tag, s[:traceMaxLineLen], len(s)))
		return
	}
	writeLocked(fmt.Sprintf("%s | %s %s", ts, tag, s))
}

// traceWarn reports that the trace could not be recorded, in the shared warning shape: the amber
// headline, then the actual file and the actual cause six spaces in. It writes the bytes directly
// rather than through internal/ui, which the import DAG grants only to the presentation owners —
// and an ACP child's stderr is an editor log, never a terminal, so there is no color to add. It
// never claims a trace exists: every caller gives up on tracing right after.
func traceWarn(path, what string, err error) {
	fmt.Fprintf(os.Stderr, "⚠ Could not record the ACP trace\n\n      %s %s:\n      %v\n", path, what, err)
}
