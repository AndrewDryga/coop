package box

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/randid"
	"github.com/AndrewDryga/coop/internal/runtime"
	"golang.org/x/sys/unix"
)

// One host bridge per launch. Only the host knows the project pool and
// launch identity. Extra callers from this launch retry without taking
// more places in the queue or keeping more bridge connections open.
type projectGate struct {
	base, launch string
	waiting      atomic.Bool
	directGate   bool
	scratchMu    sync.Mutex
	scratchBytes int64
	machine      func() runtime.Machine
}

func newProjectGate(cache string) *projectGate {
	return &projectGate{
		base:   filepath.Join(filepath.Dir(cache), "."+filepath.Base(cache)+".gate"),
		launch: randid.Hex(16),
	}
}

func (g *projectGate) serve(ctx context.Context, conn net.Conn) {
	defer conn.Close()
	interrupt := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer interrupt()
	_ = conn.SetWriteDeadline(time.Now().Add(90 * time.Minute))
	_ = g.serveStream(ctx, conn)
}

// The Docker mux owns stream closure, the Apple bridge owns its socket.
// In either case EOF is the only input and the host chooses the pool.
func (g *projectGate) serveStream(ctx context.Context, conn io.ReadWriter) error {
	if !g.waiting.CompareAndSwap(false, true) {
		_, err := conn.Write([]byte{'B'})
		return err
	}
	// EOF cancels a waiter or relinquishes a running slot. The acquisition
	// deadline must never interrupt a command after it has been admitted.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		var end [1]byte
		_, _ = conn.Read(end[:])
		cancel()
	}()
	wait, stop := context.WithTimeout(ctx, 90*time.Minute)
	slot, err := g.acquire(wait, conn)
	late := wait.Err() != nil
	stop()
	g.waiting.Store(false)
	if err != nil {
		return err
	}
	defer slot.close()
	if !late {
		if _, err := conn.Write([]byte{g.grant(ctx, slot)}); err == nil {
			<-ctx.Done()
		}
	}
	return nil
}

// The two project slots protect a cache. Different projects still draw from
// the same VM. Hold a separate lease for the maximum size of this box's
// memory mount. A failed reservation only changes the temporary directory.
func (g *projectGate) planScratch(ctx context.Context, size int64, capacity func(context.Context) runtime.Machine) {
	g.scratchMu.Lock()
	defer g.scratchMu.Unlock()
	g.scratchBytes = size
	g.machine = sync.OnceValue(func() runtime.Machine { return capacity(ctx) })
}

func (g *projectGate) grant(ctx context.Context, slot *gateTicket) byte {
	// A native broker can bind the launch to its Docker daemon after
	// the relay starts. Take the mount size and capacity as one pair.
	g.scratchMu.Lock()
	size, machine := g.scratchBytes, g.machine
	g.scratchMu.Unlock()
	if machine == nil {
		return 'G' // Apple has no memory mount.
	}
	// A direct coop-gate-slot invocation chooses a folder before running
	// the command. Only an interactive box can delegate that choice to
	// the smaller local check. Both paths still keep the project slot.
	if size < 2<<30 || g.directGate && size < 4<<30 {
		return 'D'
	}
	m := machine()
	left := runtime.MemoryBudget(m.Memory)
	if m.ID == "" || left < size {
		return 'D'
	}
	root := filepath.Join(filepath.Dir(g.base), fmt.Sprintf(".gate-scratch-%x", sha256.Sum256([]byte(m.ID))))
	if err := config.EnsurePrivateDir(root); err != nil {
		return 'D'
	}
	guard, err := filesystemControllerLock(ctx, root+".lock", true, false)
	if err != nil {
		return 'D'
	}
	defer guard.Close()
	entries, err := os.ReadDir(root)
	if err != nil {
		return 'D'
	}
	for _, entry := range entries {
		path := filepath.Join(root, entry.Name())
		f, err := filesystemControllerLock(ctx, path, true, false)
		if err == nil {
			// A crashed controller leaves an unlocked name.
			_ = os.Remove(path)
			_ = f.Close()
			continue
		}
		if !errors.Is(err, unix.EWOULDBLOCK) {
			return 'D'
		}
		prefix, _, _ := strings.Cut(entry.Name(), "-")
		reserved, err := strconv.ParseInt(prefix, 10, 64)
		if err != nil || reserved <= 0 || reserved > left-size {
			return 'D'
		}
		left -= reserved
	}
	path := filepath.Join(root, fmt.Sprintf("%d-%s", size, randid.Hex(16)))
	slot.scratch, err = filesystemControllerLock(ctx, path, true, false)
	if err != nil {
		return 'D'
	}
	return 'G'
}

// A ticket is held by flock, including while running. A controller that
// disappears leaves only unlocked names, reclaimed by the next scan.
type gateTicket struct {
	file, slot, scratch *os.File
	path                string
}

func (t *gateTicket) close() {
	if t.scratch != nil {
		_ = os.Remove(t.scratch.Name())
		_ = t.scratch.Close()
	}
	if t.file != nil {
		_ = os.Remove(t.path)
		_ = t.file.Close()
	}
	if t.slot != nil {
		_ = t.slot.Close()
	}
}

func (g *projectGate) acquire(ctx context.Context, conn io.Writer) (*gateTicket, error) {
	dir := g.base + "-queue"
	if err := config.EnsurePrivateDir(dir); err != nil {
		return nil, err
	}
	t := &gateTicket{}
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for first := true; ; first = false {
		if err := g.try(ctx, dir, t); err != nil {
			t.close()
			return nil, err
		}
		if t.slot != nil {
			return t, nil
		}
		if first {
			// Keep this connection (and its position) until grant or EOF.
			if _, err := conn.Write([]byte{'W'}); err != nil {
				t.close()
				return nil, err
			}
		}
		select {
		case <-ctx.Done():
			t.close()
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}

// Serialize only the queue scan and slot acquisition, across host processes.
// Keep the original two slot locks so existing controllers still count.
func (g *projectGate) try(ctx context.Context, dir string, t *gateTicket) error {
	lock, err := filesystemControllerLock(ctx, g.base+"-lock", true, true)
	if err != nil {
		return err
	}
	defer lock.Close()
	entries, err := os.ReadDir(dir) // zero-padded sequence numbers sort in arrival order
	if err != nil {
		return err
	}
	var waiting []string
	active := make(map[string]bool)
	var last uint64
	for _, e := range entries {
		path := filepath.Join(dir, e.Name())
		f, err := filesystemControllerLock(ctx, path, true, false)
		if err == nil {
			err = os.Remove(path)
			f.Close()
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			continue
		}
		if !errors.Is(err, unix.EWOULDBLOCK) {
			return err
		}
		number, launch, _ := strings.Cut(e.Name(), "-")
		if number == "running" {
			_, launch, _ = strings.Cut(launch, "-")
			active[launch] = true
			continue
		}
		last, err = strconv.ParseUint(number, 10, 64)
		if err != nil {
			return err
		}
		waiting = append(waiting, launch)
	}
	if t.file == nil {
		t.path = filepath.Join(dir, fmt.Sprintf("%020d-%s", last+1, g.launch))
		t.file, err = filesystemControllerLock(ctx, t.path, true, false)
		if err != nil {
			return err
		}
		waiting = append(waiting, g.launch)
	}
	// Lend both slots to one box when idle. On contention, serve the oldest
	// launch without a running gate first. No running gate is preempted.
	if len(waiting) == 0 {
		return errors.New("missing gate ticket")
	}
	next := waiting[0]
	for _, id := range waiting {
		if !active[id] {
			next = id
			break
		}
	}
	if next != g.launch {
		return nil
	}
	for i := range 2 {
		t.slot, err = filesystemControllerLock(ctx, fmt.Sprintf("%s-%d", g.base, i), true, false)
		if errors.Is(err, unix.EWOULDBLOCK) {
			continue
		}
		if err != nil {
			return err
		}
		running := filepath.Join(dir, fmt.Sprintf("running-%d-%s", i, g.launch))
		if err := os.Rename(t.path, running); err != nil {
			return err
		}
		t.path = running
		break
	}
	return nil
}
