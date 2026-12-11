package cli

import (
	"os"
	"testing"
)

func TestReaderClosedSeesAPipeWhoseReaderLeft(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if readerClosed(int(w.Fd())) {
		t.Fatal("an open pipe was reported closed")
	}
	_ = r.Close()
	if !readerClosed(int(w.Fd())) {
		t.Fatal("a pipe whose reader closed was not reported")
	}
}
