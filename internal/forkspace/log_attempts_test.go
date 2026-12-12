package forkspace

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// Each mark holds the log's size when the part it begins starts: the run's start, then every attempt.
func TestAttemptMarkerRecordsWhereEachPartBegins(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "proj")
	log, err := OpenLoopLog(repo)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	if _, err := log.WriteString("starting\n"); err != nil {
		t.Fatal(err)
	}
	marker, err := OpenAttemptMarker(repo, LoopLogPath(repo), log)
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range []struct{ task, output string }{{"alpha", "alpha works\n"}, {"beta", "beta works\n"}, {"", "all done\n"}} {
		if err := marker.Mark(part.task); err != nil {
			t.Fatal(err)
		}
		if _, err := log.WriteString(part.output); err != nil {
			t.Fatal(err)
		}
	}
	info, err := log.Stat()
	if err != nil {
		t.Fatal(err)
	}
	marks, err := ReadAttemptMarks(LoopLogPath(repo), info)
	if err != nil {
		t.Fatal(err)
	}
	id := logIdentity(info)
	want := []AttemptMark{{id, 9, ""}, {id, 9, "alpha"}, {id, 21, "beta"}, {id, 32, ""}}
	if id == "" || !reflect.DeepEqual(marks, want) {
		t.Fatalf("marks = %v, want %v", marks, want)
	}
	if got := AttemptMarksPath(LoopLogPath(repo)); filepath.Base(got) != "@loop.attempts" {
		t.Errorf("marks file = %s, want @loop.attempts beside the log", got)
	}
}

// A marker counts only bytes that land in its log, so a worker whose output is somewhere else, such
// as a terminal or another file, gets none.
func TestAttemptMarkerRefusesOutputThatIsNotTheLog(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "proj")
	log, err := OpenLog(repo, "perf")
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	other, err := os.CreateTemp(t.TempDir(), "output")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if _, err := OpenAttemptMarker(repo, LogPath(repo, "perf"), other); err == nil {
		t.Fatal("a marker opened for output that is not the log")
	}
	if pathExists(AttemptMarksPath(LogPath(repo, "perf"))) {
		t.Error("the refused marker wrote marks")
	}
	if _, err := OpenAttemptMarker(repo, LogPath(repo, "perf"), log); err != nil {
		t.Fatalf("the marker of the fork's own log = %v", err)
	}
}

// A line still being written, or left unfinished by a worker that stopped, is skipped, and so is a
// mark of another file, such as the log this path held before it was made new, wherever it falls.
func TestReadAttemptMarksSkipsUnfinishedLinesAndOtherLogs(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "proj")
	log, err := OpenLog(repo, "perf")
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	info, err := log.Stat()
	if err != nil {
		t.Fatal(err)
	}
	path, id := LogPath(repo, "perf"), logIdentity(info)
	if marks, err := ReadAttemptMarks(path, info); err != nil || marks != nil {
		t.Fatalf("no marks file = (%v, %v), want none", marks, err)
	}
	lines := []string{
		`{"log":"1:2","offset":0}`,
		`{"log":"1:2","offset":40,"task":"old"}`,
		`{"log":"` + id + `","offset":0}`,
		`{"log":"1:2","offset":3,"task":"old"}`, // a stale line after this log's own
		`{"log":"` + id + `","offset":12,"task":"alpha"}`,
		`{"log":"` + id + `","offset":30,"ta` + `{"log":"` + id + `","offset":30}`, // a stopped worker's unfinished line, and the next run's
		`{"offset":40,"task":"unknown"}`,
		`{"log":"` + id + `","offset":50,"task":"beta"}`,
		`{"log":"` + id + `","offset":70,"task":"gamma"`, // still being written
	}
	writeModeFile(t, AttemptMarksPath(path), strings.Join(lines, "\n"))
	marks, err := ReadAttemptMarks(path, info)
	if err != nil {
		t.Fatal(err)
	}
	want := []AttemptMark{{id, 0, ""}, {id, 12, "alpha"}, {id, 50, "beta"}}
	if !reflect.DeepEqual(marks, want) {
		t.Fatalf("marks = %v, want %v", marks, want)
	}
}
