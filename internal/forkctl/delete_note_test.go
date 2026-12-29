package forkctl

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// A fork of a large project takes seconds to delete, and the merge says what it is doing meanwhile. A
// quick deletion prints nothing.
func TestSlowDeletionSaysWhatItDoes(t *testing.T) {
	failed := errors.New("failed")
	for _, slow := range []bool{true, false} {
		var err error
		wait, took := time.Hour, time.Duration(0)
		if slow {
			wait, took = time.Millisecond, 100*time.Millisecond
		}
		out := captureStderr(t, func() {
			err = noteWhenSlow(wait, "Deleting the files of fork api", func() error { time.Sleep(took); return failed })
		})
		if !errors.Is(err, failed) || strings.Contains(out, "Deleting the files of fork api") != slow {
			t.Errorf("slow %v: %v, printed %q", slow, err, out)
		}
	}
}
