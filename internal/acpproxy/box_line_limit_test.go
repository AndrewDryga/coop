package acpproxy

import (
	"bufio"
	"encoding/json"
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

func TestThreadsHearWhyABoxWithAnEndlessLineIsReplaced(t *testing.T) {
	shrinkBoxLine(t, 1<<20)
	h := newProxyHarness(t, 2, nil)
	openTwoThreads(h)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		_, _ = h.children[0].outW.Write([]byte(strings.Repeat("x", 8<<20)))
	}()
	select { // the editor reads nothing yet
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("an editor that took no output kept the box alive")
	}
	wantThreadsTold(h, boxLineTooLongText())
}

// wantThreadsTold reads what the editor gets until text has reached S1 and S2. The answers to prompts the
// old box took may come around it.
func wantThreadsTold(h *proxyHarness, text string) {
	h.t.Helper()
	for told := map[string]bool{}; !told["S1"] || !told["S2"]; {
		var update struct {
			SessionID string
			Update    struct{ Content struct{ Text string } }
		}
		if params := parse(readLine(h.t, h.clientOut)).Params; len(params) > 0 {
			if err := json.Unmarshal(params, &update); err != nil {
				h.t.Fatal(err)
			}
		}
		if strings.TrimSpace(update.Update.Content.Text) == text {
			told[update.SessionID] = true
		}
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
