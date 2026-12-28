package acpproxy

import (
	"bufio"
	"errors"
	"strings"
	"testing"
	"time"
)

func shrinkBoxLine(t *testing.T, limit int) {
	was := maxBoxLine
	maxBoxLine = limit
	t.Cleanup(func() { maxBoxLine = was })
}

// A box that prints without a newline must not fill the host's memory: it ends like one that exited.
func TestBoxThatNeverEndsItsLineIsReplaced(t *testing.T) {
	shrinkBoxLine(t, 4<<20)
	h := newProxyHarness(t, 2, nil)
	h.initialize(0)
	stopped := make(chan int, 1)
	go func() {
		chunk, sent := []byte(strings.Repeat("x", 1<<20)), 0
		for sent < 64<<20 {
			n, err := h.children[0].outW.Write(chunk)
			if sent += n; err != nil {
				break
			}
		}
		stopped <- sent
	}()
	select {
	case sent := <-stopped:
		if sent > 8<<20 {
			t.Fatalf("co:op read %d MiB of one line", sent>>20)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the box was never ended")
	}
	if got := parse(readLine(t, h.childIn[1])); got.Method != "initialize" {
		t.Fatalf("the next box read %+v, want initialize", got)
	}
}

func TestReadBoxLine(t *testing.T) {
	shrinkBoxLine(t, 40)
	long := strings.Repeat("a", 39) + "\n" // longer than the reader's buffer
	br := bufio.NewReaderSize(strings.NewReader(long+"b\nrest"), 16)
	for _, want := range []string{long, "b\n"} {
		if got, err := ReadBoxLine(br); string(got) != want || err != nil {
			t.Fatalf("ReadBoxLine = %q, %v, want %q", got, err, want)
		}
	}
	if got, err := ReadBoxLine(br); string(got) != "rest" || err == nil {
		t.Fatalf("last line = %q, %v, want it with the end", got, err)
	}
	if got, err := ReadBoxLine(bufio.NewReaderSize(strings.NewReader("a"+long), 16)); len(got) != 0 || !errors.Is(err, errBoxLineTooLong) {
		t.Fatalf("a line over the limit = %d bytes, %v", len(got), err)
	}
}
