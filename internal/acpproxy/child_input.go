package acpproxy

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"math"
	"sync"
	"time"
)

// maxQueuedInput is how much a child may leave unread before the proxy holds the editor back, how much
// it reads from a held-back editor, and how much a child may leave unread of the answers to its own
// requests. A var, so tests can shrink it.
var maxQueuedInput = 64 << 20

// childReadWindow is how long a child may take none of its input while the editor waits behind it with
// more than the proxy holds. A var, so tests can shrink it.
var childReadWindow = time.Minute

// inputChunk is how much of a frame goes to the child in one write. A frame has no size limit, so a child
// that reads a large one slowly is seen to read it.
const inputChunk = 1 << 20

// inputQueue is a child's In with the wait taken out. An adapter that writes its output synchronously,
// as Node does on a pipe, reads nothing while that output waits to be read. The proxy writes to it under
// controlMu, which every line of that output needs too, so one prompt larger than the pipe, such as a
// pasted screenshot, while another thread's tool prints would stop both for good.
type inputQueue struct {
	in io.WriteCloser

	mu     sync.Mutex
	change *sync.Cond // frames, size or err changed
	frames []inputFrame
	size   int   // bytes not yet taken by the child, the chunk being written included
	owed   int   // the part of size that answers the child's own requests
	taken  int   // chunks the child has read
	err    error // the write that failed, or io.ErrClosedPipe once closed; nothing is written after it
}

type inputFrame struct {
	data   []byte
	answer bool // it answers the child's own request
}

func newInputQueue(in io.WriteCloser) *inputQueue {
	q := &inputQueue{in: in}
	q.change = sync.NewCond(&q.mu)
	go q.deliver()
	return q
}

// Write takes one whole frame and returns at once. A child that stopped reading for good is reported by
// the next Write.
func (q *inputQueue) Write(frame []byte) (int, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.addLocked(frame, false)
}

// answer queues the reply to a request of the child's own. A child that asks and never reads would
// fill the host's memory with replies, so its next line waits here until it has read enough of them.
// Replies are counted apart: nothing the editor sends can hold the child's output back.
func (q *inputQueue) answer(frame []byte) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for q.owed > maxQueuedInput && q.err == nil {
		q.change.Wait()
	}
	_, _ = q.addLocked(frame, true)
}

func (q *inputQueue) addLocked(frame []byte, answer bool) (int, error) {
	if q.err != nil {
		return 0, q.err
	}
	q.frames = append(q.frames, inputFrame{clone(frame), answer})
	q.size += len(frame)
	if answer {
		q.owed += len(frame)
	}
	q.change.Broadcast()
	return len(frame), nil
}

// answerChild replies to child's own request. The caller holds no lock, because this may wait.
func answerChild(child *Child, reply []byte) {
	if q, ok := child.In.(*inputQueue); ok {
		q.answer(reply)
		return
	}
	_, _ = child.In.Write(reply)
}

func (q *inputQueue) deliver() {
	for {
		q.mu.Lock()
		for len(q.frames) == 0 && q.err == nil {
			q.change.Wait()
		}
		if q.err != nil {
			q.mu.Unlock()
			return
		}
		frame := q.frames[0]
		q.frames[0] = inputFrame{}
		q.frames = q.frames[1:]
		q.mu.Unlock()
		for rest := frame.data; len(rest) > 0; {
			chunk := rest[:min(len(rest), inputChunk)]
			rest = rest[len(chunk):]
			_, err := q.in.Write(chunk)
			q.mu.Lock()
			q.size -= len(chunk)
			q.taken++
			if frame.answer {
				q.owed -= len(chunk)
			}
			if err != nil {
				q.failLocked(err)
				rest = nil
			}
			q.change.Broadcast()
			q.mu.Unlock()
		}
	}
}

func (q *inputQueue) failLocked(err error) {
	if q.err == nil {
		q.err, q.frames = err, nil
		q.change.Broadcast()
	}
}

// release ends delivery without closing In, which belongs to whoever started the child.
func (q *inputQueue) release() {
	q.mu.Lock()
	q.failLocked(io.ErrClosedPipe)
	q.mu.Unlock()
}

// Close also ends a write the child is not reading.
func (q *inputQueue) Close() error {
	q.release()
	return q.in.Close()
}

// waitForRoom blocks while the child is more than maxQueuedInput behind and the editor is there.
func (q *inputQueue) waitForRoom(editor context.Context) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.size <= maxQueuedInput {
		return
	}
	stop := context.AfterFunc(editor, func() {
		q.mu.Lock()
		q.change.Broadcast()
		q.mu.Unlock()
	})
	defer stop()
	for q.size > maxQueuedInput && q.err == nil && editor.Err() == nil {
		q.change.Wait()
	}
}

// waitForChildInput holds the editor back from a child that is far behind. It runs without controlMu,
// so the child's output still flows. Once full is done, a child that reads nothing at all is stopped.
func (p *proxy) waitForChildInput(editor, full context.Context) {
	p.mu.Lock()
	child := p.child
	p.mu.Unlock()
	if child == nil {
		return
	}
	if q, ok := child.In.(*inputQueue); ok {
		waiting, done := context.WithCancel(context.Background())
		defer done()
		limit, window := maxQueuedInput, childReadWindow
		defer context.AfterFunc(full, func() {
			if q.stopUnread(waiting, child, limit, window) {
				p.tellOpenThreads(unreadInputText)
			}
		})()
		q.waitForRoom(editor)
	}
}

// stopUnread stops child, like a box that exited, once it took nothing from q for a whole window while
// over limit bytes wait. A child that has answered nothing yet may still be starting, which
// watchFirstAnswer decides. It reports whether it stopped child. The threads hear of it only after the
// stop: an editor that takes no output must not keep the box alive.
func (q *inputQueue) stopUnread(waiting context.Context, child *Child, limit int, window time.Duration) bool {
	taken := -1
	for {
		q.mu.Lock()
		stuck := q.taken == taken && q.size > limit
		taken = q.taken
		q.mu.Unlock()
		if stuck && child.answered.Load() && waiting.Err() == nil {
			Trace("box %s read none of its input for %s; ending it", child.Provider, window)
			fmt.Fprint(warnOut, "⚠ The agent stopped reading your messages\n\n      co:op is restarting its box.\n")
			child.Stop()
			return true
		}
		select {
		case <-waiting.Done():
			return false
		case <-time.After(window):
		}
	}
}

// readEditor hands each editor line to p and returns once the editor is gone and its lines are handed
// on. A line is read only when the one before it is done, so a reload leaves the rest for the next
// process. The exception is an editor held back from a child that is behind: it is read ahead, up to
// maxQueuedInput, because its end shows only after everything it sent. An editor that sent
// more than that may have left unseen, so then a child that reads nothing is stopped.
func (p *proxy) readEditor(in io.Reader) {
	var (
		mu     sync.Mutex
		change = sync.NewCond(&mu)
		ahead  [][]byte
		size   int
		busy   bool   // a line is being handed on
		held   bool   // it is, and waits for the child
		full   func() // ends the wait's patience with a child that reads nothing
	)
	editor, gone := context.WithCancel(context.Background())
	go func() {
		_ = readLines(bufio.NewReaderSize(in, readBuf), math.MaxInt, func(line []byte) error {
			mu.Lock()
			defer mu.Unlock()
			ahead, size = append(ahead, line), size+len(line)
			change.Broadcast()
			for (busy || len(ahead) > 0) && (!held || size > maxQueuedInput) {
				if held {
					full()
				}
				change.Wait()
			}
			return nil
		})
		mu.Lock()
		gone()
		change.Broadcast()
		mu.Unlock()
	}()
	mu.Lock()
	defer mu.Unlock()
	for {
		for len(ahead) == 0 && editor.Err() == nil {
			change.Wait()
		}
		if len(ahead) == 0 {
			return
		}
		line := ahead[0]
		ahead[0] = nil
		ahead, size = ahead[1:], size-len(line)
		busy = true
		mu.Unlock()
		p.fromClient(line)
		mu.Lock()
		isFull, markFull := context.WithCancel(context.Background())
		held, full = true, markFull
		change.Broadcast()
		mu.Unlock()
		p.waitForChildInput(editor, isFull)
		markFull()
		mu.Lock()
		held, busy = false, false
		change.Broadcast()
	}
}
