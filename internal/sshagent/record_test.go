package sshagent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	testRunA = "0123456789abcdef0123456789abcdef"
	testRunB = "fedcba9876543210fedcba9876543210"
)

// What a run's coop writes, the views read back: every decision in order, the run's project and
// mode, when it started, and how many decisions the log did not keep.
func TestReadRunLogReadsWhatRunLogWrote(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ssh-runs")
	log, err := OpenRunLog(dir, testRunA, "/work/app", "open")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 11, 30, 15, 4, 5, 0, time.UTC)
	log.now = func() time.Time { return start }
	log.Record(Event{Conn: 1, Kind: KindSign, Allowed: true, Host: "github.com", Port: 22, User: "git", Key: "SHA256:k"})
	log.now = func() time.Time { return start.Add(time.Minute) }
	log.Record(Event{Conn: 2, Kind: KindRequest, Reason: ReasonChangeRefused, Request: "remove_all_identities"})
	log.lines = MaxRunLogLines // the rest is only counted
	log.Record(Event{Conn: 3, Kind: KindList, Allowed: true})
	if err := log.Close(); err != nil {
		t.Fatal(err)
	}
	got, err := ReadRunLog(dir, testRunA)
	if err != nil {
		t.Fatal(err)
	}
	if got.Run != testRunA || got.Project != "/work/app" || got.Mode != "open" || !got.Started.Equal(start) ||
		len(got.Lines) != 2 || got.Lost != 1 || got.Unreadable != 0 {
		t.Fatalf("ReadRunLog = %+v", got)
	}
	if l := got.Lines[1]; l.Kind != KindRequest || l.Allowed || l.Reason != ReasonChangeRefused || l.Request != "remove_all_identities" {
		t.Fatalf("second decision = %+v", l)
	}
}

// A line that is not this run's decision is counted, never shown: another run's line, another
// version, unknown fields, junk, and a line too long to be Coop's (which ends the read).
func TestReadRunLogCountsWhatIsNotThisRunsDecision(t *testing.T) {
	dir := t.TempDir()
	good := `{"v":1,"at":"2026-11-30T15:04:05Z","run":"` + testRunA + `","kind":"sign","allowed":true,"host":"github.com"}`
	lines := []string{
		good,
		`{"v":1,"at":"2026-11-30T15:04:05Z","run":"` + testRunB + `","kind":"sign","allowed":true}`,
		`{"v":2,"at":"2026-11-30T15:04:05Z","run":"` + testRunA + `","kind":"sign","allowed":true}`,
		`{"v":1,"at":"2026-11-30T15:04:05Z","run":"` + testRunA + `","kind":"sign","allowed":true,"signature":"AAAA"}`,
		`{"v":1,"run":"` + testRunA + `","allowed":false}`,
		`not json`,
		good,
		`{"v":1,"run":"` + testRunA + `","kind":"lost","count":7}`,
		`{"v":1,"run":"` + testRunA + `","kind":"sign","host":"` + strings.Repeat("x", maxLogLine) + `"}`,
		good, // after a line too long to read, nothing more is
	}
	if err := os.WriteFile(filepath.Join(dir, testRunA+".jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := ReadRunLog(dir, testRunA)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Lines) != 2 || got.Lost != 7 || got.Unreadable != 6 {
		t.Fatalf("ReadRunLog = %d lines, lost %d, unreadable %d; want 2, 7, 6", len(got.Lines), got.Lost, got.Unreadable)
	}
}

// The reader takes only a run's own regular file, named for a run ID.
func TestReadRunLogRefusesWhatIsNotARunsLog(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "elsewhere")
	if err := os.WriteFile(target, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, testRunA+".jsonl")); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadRunLog(dir, testRunA); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("a linked log = %v", err)
	}
	if _, err := ReadRunLog(dir, "../elsewhere"); err == nil || !strings.Contains(err.Error(), "not a run ID") {
		t.Fatalf("a path for a run = %v", err)
	}
}

// RunLogs lists every run's log; a missing folder holds none, other files are skipped and a log
// that cannot be read is counted.
func TestRunLogsReadsEveryRunsLog(t *testing.T) {
	if logs, unreadable, err := RunLogs(filepath.Join(t.TempDir(), "missing")); logs != nil || unreadable != 0 || err != nil {
		t.Fatalf("a missing folder = %v, %d, %v", logs, unreadable, err)
	}
	dir := t.TempDir()
	for name, body := range map[string]string{
		testRunA + ".jsonl": `{"v":1,"run":"` + testRunA + `","kind":"list","allowed":true}` + "\n",
		"notes.txt":         "x",
		"short.jsonl":       "x",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, testRunB+".jsonl"), 0o700); err != nil {
		t.Fatal(err)
	}
	logs, unreadable, err := RunLogs(dir)
	if err != nil || unreadable != 1 || len(logs) != 1 || logs[0].Run != testRunA || len(logs[0].Lines) != 1 {
		t.Fatalf("RunLogs = %+v, %d, %v", logs, unreadable, err)
	}
}
