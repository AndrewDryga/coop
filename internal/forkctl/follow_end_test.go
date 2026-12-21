package forkctl

import (
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// followUntil runs a follow of path into w and fails the test unless it ends by itself: no new
// line is written after it starts, which is how the stuck followers were found.
func followUntil(t *testing.T, path string, w io.Writer, then func()) {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		_, err := StreamLog(path, true, true, w)
		done <- err
	}()
	time.Sleep(400 * time.Millisecond) // the follow has read the log and is waiting
	select {
	case err := <-done:
		t.Fatalf("the follow ended before anything changed: %v", err)
	default:
	}
	then()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("the follow ended with an error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the follow still waits for a new line")
	}
}

func followLog(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fork.log")
	if err := os.WriteFile(path, []byte("one line\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestFollowEndsWhenItsParentIsGone(t *testing.T) {
	var parent atomic.Int64
	parent.Store(4242)
	old := followParent
	followParent = func() int { return int(parent.Load()) }
	t.Cleanup(func() { followParent = old })
	// The process that started the follow quit: this one now belongs to another parent.
	followUntil(t, followLog(t), io.Discard, func() { parent.Store(1) })
}

func TestFollowEndsWhenItsLogIsRemoved(t *testing.T) {
	path := followLog(t)
	// coop fork rm deletes the fork's log with the fork.
	followUntil(t, path, io.Discard, func() {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	})
}

func TestFollowEndsWhenItsReaderClosesTheOutput(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	go io.Copy(io.Discard, r)
	// The reader of the follow's output closed its end, and no line comes to fail a write on.
	followUntil(t, followLog(t), w, func() { r.Close() })
}

func TestTaskFollowEndsWhenItsParentIsGone(t *testing.T) {
	var parent atomic.Int64
	parent.Store(4242)
	old := followParent
	followParent = func() int { return int(parent.Load()) }
	t.Cleanup(func() { followParent = old })
	path := followLog(t)
	done := make(chan error, 1)
	go func() {
		_, err := StreamTaskLog(path, "some-task", true, io.Discard)
		done <- err
	}()
	time.Sleep(400 * time.Millisecond)
	parent.Store(1)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the task follow still waits")
	}
}

// A capture into a file is left running on purpose (nohup … > out.log &): the shell that started
// it quits and the follow goes on. Its log's removal still ends it.
func TestFollowIntoAFileOutlivesItsParent(t *testing.T) {
	var parent atomic.Int64
	parent.Store(4242)
	old := followParent
	followParent = func() int { return int(parent.Load()) }
	t.Cleanup(func() { followParent = old })
	log, err := os.Open(followLog(t))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	capture, err := os.Create(filepath.Join(t.TempDir(), "out.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer capture.Close()
	toFile, toNothing := newFollowEnd(capture), newFollowEnd(io.Discard)
	parent.Store(1)
	if toFile.ended(log) {
		t.Fatal("a follow into a file ended when its parent changed")
	}
	if !toNothing.ended(log) {
		t.Fatal("a follow with no file to write ended only for a file")
	}
	if err := os.Remove(log.Name()); err != nil {
		t.Fatal(err)
	}
	if !toFile.ended(log) {
		t.Fatal("a follow into a file went on after its log was removed")
	}
}
