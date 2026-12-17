package forkctl

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/forkspace"
)

func TestDesktopForkWrite(t *testing.T) {
	repo, ws, id, _ := isolatedTestFork(t)
	run := func(path, action string) error {
		return HoldDesktopFork(repo, id.Name, path, action, strings.NewReader(""), io.Discard)
	}
	if err := run(repo, "pull"); err == nil {
		t.Fatal("accepted the project in place of its fork")
	}
	var ready bytes.Buffer
	if err := HoldDesktopFork(repo, id.Name, ws, "pull", strings.NewReader(""), &ready); err != nil || ready.String() != "ready true\n" {
		t.Fatalf("clean fork %q: %v", ready.String(), err)
	}
	if err := os.WriteFile(filepath.Join(ws, "mine"), []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := run(ws, "pull"); err == nil {
		t.Fatal("accepted a dirty fork for pull")
	}
	if err := run(ws, "edit"); err != nil {
		t.Fatal(err)
	}
}

func TestDesktopForkWriteHoldsLockUntilPipeCloses(t *testing.T) {
	repo, ws, _, id, _ := prepareForkTaskCandidate(t, "topic")
	read, done := io.Pipe()
	ready, signal := io.Pipe()
	defer read.Close()
	defer ready.Close()
	defer done.Close()
	result := make(chan error, 1)
	go func() {
		err := HoldDesktopFork(repo, id.Name, ws, "edit", read, signal)
		signal.CloseWithError(err)
		result <- err
	}()
	msg := make([]byte, len("ready false\n"))
	if _, err := io.ReadFull(ready, msg); err != nil || string(msg) != "ready false\n" {
		t.Fatalf("ordinary fork %q: %v", msg, err)
	}
	if unlock, ok := forkspace.TryLockState(repo, id.Name); ok {
		unlock()
		t.Fatal("operation did not keep the fork locked")
	}
	done.Close()
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	unlock, ok := forkspace.TryLockState(repo, id.Name)
	if !ok {
		t.Fatal("closing the pipe did not release the lock")
	}
	unlock()
}
