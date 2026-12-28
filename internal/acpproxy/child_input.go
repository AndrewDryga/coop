package acpproxy

import (
	"io"
	"sync"
)

// maxQueuedInput is how much a child may leave unread before the proxy stops reading the editor. A var,
// so tests can shrink it.
var maxQueuedInput = 64 << 20

// inputQueue is a child's In with the wait taken out. An adapter that writes its output synchronously,
// as Node does on a pipe, reads nothing while that output waits to be read. The proxy writes to it under
// controlMu, which every line of that output needs too, so one prompt larger than the pipe, such as a
// pasted screenshot, while another thread's tool prints would stop both for good.
type inputQueue struct {
	in io.WriteCloser

	mu     sync.Mutex
	change *sync.Cond // frames, size or err changed
	frames [][]byte
	size   int   // bytes not yet taken by the child, the frame being written included
	err    error // the write that failed, or io.ErrClosedPipe once closed; nothing is written after it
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
	if q.err != nil {
		return 0, q.err
	}
	q.frames = append(q.frames, clone(frame))
	q.size += len(frame)
	q.change.Broadcast()
	return len(frame), nil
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
		q.frames[0] = nil
		q.frames = q.frames[1:]
		q.mu.Unlock()
		_, err := q.in.Write(frame)
		q.mu.Lock()
		q.size -= len(frame)
		if err != nil {
			q.failLocked(err)
		}
		q.change.Broadcast()
		q.mu.Unlock()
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

// waitForRoom blocks while the child is more than maxQueuedInput behind.
func (q *inputQueue) waitForRoom() {
	q.mu.Lock()
	for q.size > maxQueuedInput && q.err == nil {
		q.change.Wait()
	}
	q.mu.Unlock()
}

// waitForChildInput holds the editor back from a child that is far behind. It runs without controlMu,
// so the child's output still flows.
func (p *proxy) waitForChildInput() {
	p.mu.Lock()
	child := p.child
	p.mu.Unlock()
	if child == nil {
		return
	}
	if q, ok := child.In.(*inputQueue); ok {
		q.waitForRoom()
	}
}
