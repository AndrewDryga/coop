package ui

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// With a live sink set, ui status lines route through it (so the loop bar can scroll them above
// itself) instead of straight to stderr — and the trailing newline is trimmed (the region positions
// lines itself). nil restores the default.
func TestLiveSinkRoutesOutput(t *testing.T) {
	var got []string
	SetLiveSink(func(s string) { got = append(got, s) })
	defer SetLiveSink(nil)

	Note("hello %d", 1)
	OK("done")

	if len(got) != 2 {
		t.Fatalf("expected 2 lines through the sink, got %d: %v", len(got), got)
	}
	if got[0] != "hello 1" {
		t.Errorf("Note not routed through the sink verbatim (no tool prefix): %q", got[0])
	}
	if strings.HasSuffix(got[0], "\n") {
		t.Errorf("sink line should have its trailing newline trimmed: %q", got[0])
	}
}

// HoldStderr keeps ui lines out while it runs: a line another goroutine writes then comes after
// what fn wrote, whole.
func TestHoldStderrKeepsUILinesOut(t *testing.T) {
	out := captureStderr(t, func() {
		written := make(chan struct{})
		HoldStderr(func() {
			go func() { Note("late"); close(written) }()
			select {
			case <-written:
				t.Error("a ui line was written while stderr was held")
			case <-time.After(100 * time.Millisecond):
			}
			fmt.Fprint(os.Stderr, "held\n")
		})
		<-written
	})
	if out != "held\nlate\n" {
		t.Fatalf("stderr = %q, want the held write before the ui line", out)
	}
}
