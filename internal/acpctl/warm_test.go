package acpctl

import (
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/acpproxy"
	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/testutil/wait"
)

func TestWarmPool(t *testing.T) {
	var mu sync.Mutex
	spawns := map[string]int{}
	stopped := map[string]int{}
	mk := func(provider string) (*acpproxy.Child, error) {
		mu.Lock()
		spawns[provider]++
		mu.Unlock()
		return &acpproxy.Child{Provider: provider, Account: "default", Image: "img", Stop: func() { mu.Lock(); stopped[provider]++; mu.Unlock() }}, nil
	}

	p := NewWarmPool(true, mk)
	if p.HasCandidate("codex") {
		t.Fatal("cold start has no warm candidate")
	}
	// refill warms once; a second refill while one is held is a no-op (not a double-spawn).
	p.Refill("codex")
	p.Refill("codex")
	if spawns["codex"] != 1 || !p.HasCandidate("codex") {
		t.Errorf("refill should spawn exactly once while a box is held, got %d", spawns["codex"])
	}
	// checkout hands the box to the caller and empties the slot.
	// A box serves only the account it started on; a switch to another account leaves it parked.
	if c := p.Checkout("codex", "work", "img", ""); c != nil {
		t.Error("checkout handed a default-account box to a switch to another account")
	}
	if c := p.Checkout("codex", "default", "img", ""); c == nil {
		t.Error("checkout should return the warmed box")
	}
	if c := p.Checkout("codex", "", "img", ""); c != nil || p.HasCandidate("codex") {
		t.Error("checkout should empty the slot")
	}
	// After checkout, refill re-populates.
	p.Refill("codex")
	if spawns["codex"] != 2 {
		t.Errorf("refill after checkout should spawn again, got %d", spawns["codex"])
	}
	// reap Stops all held boxes and clears the pool.
	p.Refill("antigravity")
	p.Reap()
	if stopped["codex"] != 1 || stopped["antigravity"] != 1 {
		t.Errorf("reap should Stop every held box: codex=%d antigravity=%d", stopped["codex"], stopped["antigravity"])
	}
	if c := p.Checkout("codex", "", "img", ""); c != nil {
		t.Error("reap should have cleared the pool")
	}
	// A disabled pool warms nothing.
	d := NewWarmPool(false, mk)
	d.Refill("claude")
	if c := d.Checkout("claude", "", "img", ""); c != nil {
		t.Error("a disabled pool must warm nothing")
	}
}

// A box from an image a rebuild replaced can serve no switch again: it is stopped rather than reused
// or kept, and an image nobody could tell ("") reuses nothing.
func TestWarmPoolStopsABoxFromAReplacedImage(t *testing.T) {
	stopped := 0
	p := NewWarmPool(true, func(provider string) (*acpproxy.Child, error) {
		return &acpproxy.Child{Provider: provider, Account: "default", Image: "img", Stop: func() { stopped++ }}, nil
	})
	p.Refill("codex")
	if c := p.Checkout("codex", "default", "rebuilt", ""); c != nil || stopped != 1 {
		t.Fatalf("a box from an older image was reused or kept (stopped=%d)", stopped)
	}
	p.Refill("codex")
	if c := p.Checkout("codex", "default", "", ""); c != nil || stopped != 1 {
		t.Fatalf("a box was reused, or stopped, without knowing the current image (stopped=%d)", stopped)
	}
	if p.Checkout("codex", "default", "img", "") == nil {
		t.Fatal("a box checked against an image nobody could tell was not left parked")
	}
}

// A filtered session that adopted a newly approved policy must never lend a box admitted under the
// one it replaced: like a rebuilt image's box, it is stopped, and a box of the current policy serves.
func TestWarmPoolNeverLendsABoxFromAnotherPolicy(t *testing.T) {
	policy, stopped := "old-policy", 0
	p := NewWarmPool(true, func(provider string) (*acpproxy.Child, error) {
		return &acpproxy.Child{Provider: provider, Account: "default", Image: "img", Policy: policy, Stop: func() { stopped++ }}, nil
	})
	p.Refill("codex")
	if c := p.Checkout("codex", "default", "img", "new-policy"); c != nil || stopped != 1 {
		t.Fatalf("a box admitted under the replaced policy was lent or kept (stopped=%d)", stopped)
	}
	policy = "new-policy"
	p.Refill("codex")
	if c := p.Checkout("codex", "default", "img", "new-policy"); c == nil || c.Policy != "new-policy" {
		t.Fatalf("a box of the current policy was not lent: %+v", c)
	}
}

// Draining for a replaced policy stops what is parked now and keeps the pool open; a fill already in
// flight stops the box it brings back and starts another, so its slot is filled under the current
// policy instead of left empty.
func TestWarmPoolDrainStopsParkedBoxesAndRestartsAnInFlightFill(t *testing.T) {
	var mu sync.Mutex
	stopped, spawns := map[string]int{}, map[string]int{}
	spawning, release := make(chan struct{}), make(chan struct{})
	p := NewWarmPool(true, func(provider string) (*acpproxy.Child, error) {
		mu.Lock()
		spawns[provider]++
		first := spawns[provider] == 1
		mu.Unlock()
		if provider == "claude" && first {
			close(spawning)
			<-release
		}
		return &acpproxy.Child{Provider: provider, Image: "img", Stop: func() {
			mu.Lock()
			stopped[provider]++
			mu.Unlock()
		}}, nil
	})
	p.Refill("codex")
	filled := make(chan struct{})
	go func() { p.Refill("claude"); close(filled) }()
	<-spawning // started before the drain
	p.Drain()
	close(release)
	<-filled
	mu.Lock()
	gotStopped, gotSpawns := map[string]int{"codex": stopped["codex"], "claude": stopped["claude"]}, spawns["claude"]
	mu.Unlock()
	if gotStopped["codex"] != 1 || gotStopped["claude"] != 1 || gotSpawns != 2 {
		t.Fatalf("drain stopped %v after %d claude spawns, want the parked codex box and the overtaken claude box stopped and claude spawned again", gotStopped, gotSpawns)
	}
	if p.Checkout("codex", "", "img", "") != nil {
		t.Fatal("a drained pool lent a box it held before the drain")
	}
	if p.Checkout("claude", "", "img", "") == nil {
		t.Fatal("the overtaken fill left its slot empty")
	}
	p.Reap()
}

// Stopping a parked box it will not lend — a spare of the active provider, or one from a replaced
// image — is teardown the pool owns: Reap must not return while that stop is still running.
func TestWarmPoolReapWaitsForAnEvictionsStop(t *testing.T) {
	stopping, release := make(chan struct{}), make(chan struct{})
	p := NewWarmPool(true, func(provider string) (*acpproxy.Child, error) {
		return &acpproxy.Child{Provider: provider, Image: "img", Stop: func() {
			if provider == "codex" {
				close(stopping)
				<-release
			}
		}}, nil
	})
	p.Refill("codex")
	go p.Rebalance("codex", nil) // codex became active: its spare is stopped
	<-stopping
	reaped := make(chan struct{})
	go func() { p.Reap(); close(reaped) }()
	select {
	case <-reaped:
		t.Fatal("Reap returned while the spare's stop was still running")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	select {
	case <-reaped:
	case <-time.After(wait.Deadline):
		t.Fatal("Reap never returned after the spare stopped")
	}
}

// The editor's Provider selector always resolves an account, so a switch the pool can serve is a plain
// target at the provider's default model and effort — the target a warm box runs — whatever its account.
func TestWarmSwitch(t *testing.T) {
	for _, c := range []struct {
		name string
		t    agents.Target
		ps   string
		ok   bool
		warm bool
	}{
		{"bare provider", agents.Target{Provider: "codex"}, "", true, true},
		{"selector switch: account resolved", agents.Target{Provider: "codex", Accounts: []string{"work"}}, "", true, true},
		{"the default model and effort spelled out", agents.Target{Provider: "codex", Model: "gpt-5.6", Effort: "high", Accounts: []string{"work"}}, "", true, true},
		{"another model", agents.Target{Provider: "codex", Model: "gpt-5.6-sol"}, "", true, false},
		{"another effort", agents.Target{Provider: "codex", Effort: "xhigh"}, "", true, false},
		{"two accounts", agents.Target{Provider: "codex", Accounts: []string{"work", "personal"}}, "", true, false},
		{"fast mode", agents.Target{Provider: "codex", Fast: true}, "", true, false},
		{"preset", agents.Target{Provider: "claude"}, "frontier", true, false},
		{"no target", agents.Target{}, "", false, false},
	} {
		if got := WarmSwitch(c.t, c.ps, c.ok, "gpt-5.6", "high"); got != c.warm {
			t.Errorf("%s: WarmSwitch = %v, want %v", c.name, got, c.warm)
		}
	}
}

// After a switch the pool holds one box for each provider the session is not using: the provider just
// left is warmed, and a spare of the one now active is stopped rather than kept idle.
func TestWarmPoolRebalanceCentresOnTheActiveProvider(t *testing.T) {
	var mu sync.Mutex
	spawns, stopped := map[string]int{}, map[string]int{}
	p := NewWarmPool(true, func(provider string) (*acpproxy.Child, error) {
		mu.Lock()
		spawns[provider]++
		mu.Unlock()
		return &acpproxy.Child{Provider: provider, Account: "default", Image: "img", Stop: func() { mu.Lock(); stopped[provider]++; mu.Unlock() }}, nil
	})
	p.Rebalance("claude", []string{"codex", "antigravity"}) // launch: claude active
	if spawns["codex"] != 1 || spawns["antigravity"] != 1 || spawns["claude"] != 0 {
		t.Fatalf("launch warmed %v, want codex and antigravity only", spawns)
	}
	if c := p.Checkout("codex", "default", "img", ""); c == nil { // switch claude → codex, served warm
		t.Fatal("no warm codex box")
	}
	p.Rebalance("codex", []string{"claude", "antigravity"})
	if spawns["claude"] != 1 || spawns["antigravity"] != 1 || spawns["codex"] != 1 {
		t.Fatalf("after the switch the pool warmed %v, want the provider left (claude) and nothing twice", spawns)
	}
	p.Refill("codex") // a spare of the active provider, as a cold switch to a pinned model would leave it
	p.Rebalance("codex", []string{"claude", "antigravity"})
	if stopped["codex"] != 1 || p.Checkout("codex", "", "img", "") != nil {
		t.Fatalf("the active provider's spare was not stopped: stopped=%v", stopped)
	}
	p.Reap()
	if stopped["claude"] != 1 || stopped["antigravity"] != 1 {
		t.Fatalf("reap left parked boxes running: stopped=%v", stopped)
	}
	// A reaped or disabled pool rebalances to nothing.
	p.Rebalance("claude", []string{"codex"})
	if spawns["codex"] != 2 {
		t.Fatalf("a reaped pool spawned: %v", spawns)
	}
}

// Reap runs on supervisor exit (a deferred call plus an explicit one on the reload path, see
// cmdACPSupervise). It must not report teardown complete while a Refill is still spawning: the
// supervisor exits, and the container, cidfile and pipes that spawn just created have nobody left
// to stop them. It must also keep the pool lock OFF the injected callbacks — the real Child.Stop
// kills a process group, waits for it, and removes a container, so a fill that needs the lock to
// clean up after itself would be stuck behind that teardown.
func TestWarmPoolReapDrainsAnInFlightRefill(t *testing.T) {
	lateSpawning := make(chan struct{})
	releaseLate := make(chan struct{})
	heldStopping := make(chan struct{})
	releaseHeld := make(chan struct{})
	lateStopping := make(chan struct{})
	releaseLateStop := make(chan struct{})

	var order struct {
		sync.Mutex
		events []string
	}
	note := func(what string) {
		order.Lock()
		order.events = append(order.events, what)
		order.Unlock()
	}

	p := NewWarmPool(true, func(provider string) (*acpproxy.Child, error) {
		if provider == "late" {
			close(lateSpawning)
			<-releaseLate
		}
		return &acpproxy.Child{Image: "img", Stop: func() {
			if provider == "held" {
				close(heldStopping)
				<-releaseHeld
				return
			}
			close(lateStopping)
			<-releaseLateStop
			note("late child stopped")
		}}, nil
	})

	p.Refill("held") // the pool is holding one warm box when teardown starts

	filled := make(chan struct{})
	go func() { p.Refill("late"); close(filled) }()
	<-lateSpawning // the second fill is past the pool lock and inside spawn

	reaped := make(chan struct{})
	go func() { p.Reap(); note("reap returned"); close(reaped) }()
	<-heldStopping // Reap has disabled the pool and is stopping what it held

	// The in-flight spawn now returns a child the disabled pool refuses, so Refill has to stop it
	// itself — which needs the pool lock. Reap is still inside a Stop callback here, so it must not
	// be holding that lock.
	close(releaseLate)
	select {
	case <-lateStopping:
	case <-time.After(wait.Deadline):
		t.Fatal("the in-flight fill could not stop its own child — Reap is running a Stop callback under the pool lock")
	}

	close(releaseHeld)
	close(releaseLateStop)
	<-filled
	select {
	case <-reaped:
	case <-time.After(wait.Deadline):
		t.Fatal("Reap never returned after the in-flight fill drained")
	}

	order.Lock()
	defer order.Unlock()
	// Stopping the late child completes strictly inside Refill, so a Reap that waits for its fills
	// can only return afterwards. The reverse order is the leak: teardown "finished" with a live box.
	if want := []string{"late child stopped", "reap returned"}; !slices.Equal(order.events, want) {
		t.Fatalf("Reap must return only after the in-flight fill stopped its child, got %v", order.events)
	}
	if c := p.Checkout("late", "", "img", ""); c != nil {
		t.Error("a box spawned after Reap must never be stored in the pool")
	}
}

// Child.Stop and Child.SetActive are injected callbacks that reach into coop and the container
// runtime. Running one under the pool mutex serializes teardown behind it and invites a re-entrant
// deadlock — a callback that so much as consults the pool would hang forever. This test drives the
// pool from a single goroutine, so a failed TryLock can only mean the pool itself holds the lock.
func TestWarmPoolCallbacksRunOutsideTheLock(t *testing.T) {
	var p *WarmPool
	var underLock []string
	probe := func(name string) {
		if p.mu.TryLock() {
			p.mu.Unlock()
			return
		}
		underLock = append(underLock, name)
	}
	p = NewWarmPool(true, func(string) (*acpproxy.Child, error) {
		return &acpproxy.Child{
			Image:     "img",
			Stop:      func() { probe("Stop") },
			SetActive: func(bool) { probe("SetActive") },
		}, nil
	})
	p.Refill("codex")                  // parks the box: SetActive(false)
	p.Checkout("codex", "", "img", "") // hands it to the caller: SetActive(true)
	p.Refill("codex")                  // warm again, so Reap has something to stop
	p.Reap()                           // stops it: Stop()
	if len(underLock) > 0 {
		t.Fatalf("pool callbacks ran while the pool mutex was held: %v", underLock)
	}
}

// Reap is reachable twice on the same pool (the deferred supervisor-exit call plus the explicit one
// before a reload re-exec). Once the stops moved outside the lock, "each box stopped exactly once"
// stopped being a free consequence of the mutex, so pin it — including two callers racing.
func TestWarmPoolReapStopsEachBoxExactlyOnce(t *testing.T) {
	var mu sync.Mutex
	stopped := map[string]int{}
	p := NewWarmPool(true, func(provider string) (*acpproxy.Child, error) {
		return &acpproxy.Child{Stop: func() { mu.Lock(); stopped[provider]++; mu.Unlock() }}, nil
	})
	p.Refill("codex")
	p.Refill("antigravity")

	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() { defer wg.Done(); p.Reap() }()
	}
	wg.Wait()
	p.Reap() // and a third, after the fact

	mu.Lock()
	defer mu.Unlock()
	if stopped["codex"] != 1 || stopped["antigravity"] != 1 {
		t.Fatalf("every held box must be stopped exactly once, got %v", stopped)
	}
}

// Closing an editor stops every parked box, and a filtered one takes about two seconds to tear its own
// gateway down; they are independent runs, so Reap stops them together, not one after another.
func TestWarmPoolReapStopsParkedBoxesTogether(t *testing.T) {
	var inStop sync.WaitGroup
	inStop.Add(2)
	both := make(chan struct{})
	go func() { inStop.Wait(); close(both) }()
	p := NewWarmPool(true, func(provider string) (*acpproxy.Child, error) {
		return &acpproxy.Child{Provider: provider, Image: "img", Stop: func() {
			inStop.Done()
			<-both // each stop finishes only once the other has started
		}}, nil
	})
	p.Refill("codex")
	p.Refill("antigravity")
	reaped := make(chan struct{})
	go func() { p.Reap(); close(reaped) }()
	select {
	case <-reaped:
	case <-time.After(wait.Deadline):
		t.Fatal("Reap stops parked boxes one at a time")
	}
}

// testBox is a parked box with a process behind it, as spawnBox makes one: Stop ends the process, and
// die ends it by itself. Either closes WaitDone, once.
type testBox struct {
	child *acpproxy.Child
	done  chan struct{}
	end   sync.Once
	stops atomic.Int32
}

func newTestBox(provider string) *testBox {
	b := &testBox{done: make(chan struct{})}
	b.child = &acpproxy.Child{Provider: provider, Account: "default", Image: "img", WaitDone: b.done, Stop: func() {
		b.stops.Add(1)
		b.die()
	}}
	return b
}

func (b *testBox) die() { b.end.Do(func() { close(b.done) }) }

// testBoxes is a pool's spawn that records every box it starts; with dead set, each exits as it starts.
type testBoxes struct {
	mu    sync.Mutex
	boxes []*testBox
	dead  bool
}

func (s *testBoxes) spawn(provider string) (*acpproxy.Child, error) {
	b := newTestBox(provider)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.boxes = append(s.boxes, b)
	if s.dead {
		b.die()
	}
	return b.child, nil
}

func (s *testBoxes) all() []*testBox {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.boxes)
}

func (s *testBoxes) setDead(dead bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dead = dead
}

func parkedBox(p *WarmPool, provider string) *acpproxy.Child {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.boxes[provider]
}

// A parked box can exit (a host that slept stopped it, say). The pool stops it, so its process group and
// container go too, and parks another in its slot: a switch then takes a running box, not the dead one.
// A box that lived past its start is replaced however often that happens.
func TestWarmPoolReplacesAParkedBoxThatExited(t *testing.T) {
	quick := warmQuickExit
	warmQuickExit = 0 // every box here lived past its start
	t.Cleanup(func() { warmQuickExit = quick })
	spawned := &testBoxes{}
	p := NewWarmPool(true, spawned.spawn)
	p.Refill("codex")
	for i := range warmQuickExits + 2 {
		dead := spawned.all()[i]
		dead.die()
		wait.For(t, "the pool to park another codex box", func() bool {
			c := parkedBox(p, "codex")
			return c != nil && c != dead.child
		})
		if n := dead.stops.Load(); n != 1 {
			t.Fatalf("the box that exited was stopped %d times, want once", n)
		}
	}
	all := spawned.all()
	c := p.Checkout("codex", "default", "img", "")
	if c != all[len(all)-1].child || !c.Warm {
		t.Fatalf("checkout lent %+v, want the running replacement marked warm", c)
	}
	c.Stop() // the caller owns what it was lent
	p.Reap()
}

// A box that exits as it starts would start again in a loop. The pool replaces a few, then leaves the
// slot empty, and the next Rebalance tries again. A box a switch took stayed up, so the count starts over.
func TestWarmPoolStopsReplacingABoxThatKeepsExiting(t *testing.T) {
	spawned := &testBoxes{dead: true}
	p := NewWarmPool(true, spawned.spawn)
	giveUp := func(boxes int) {
		t.Helper()
		wait.For(t, "the pool to give up on codex", func() bool {
			all := spawned.all()
			return len(all) == boxes && all[boxes-1].stops.Load() == 1
		})
		p.fills.Wait() // the last eviction has stopped its box: anything it would start has started
		if n := len(spawned.all()); n != boxes {
			t.Fatalf("the pool started %d codex boxes, want %d", n, boxes)
		}
		if p.Checkout("codex", "default", "img", "") != nil {
			t.Fatal("the pool lent a codex box after giving up")
		}
	}
	p.Refill("codex")
	giveUp(warmQuickExits)
	spawned.setDead(false)
	p.Rebalance("claude", []string{"codex"})
	lent := p.Checkout("codex", "default", "img", "")
	if lent == nil {
		t.Fatal("the next rebalance did not start codex again")
	}
	lent.Stop() // the caller owns what it was lent
	spawned.setDead(true)
	p.Rebalance("claude", []string{"codex"})
	giveUp(2*warmQuickExits + 1)
	for i, b := range spawned.all() {
		if n := b.stops.Load(); n != 1 {
			t.Fatalf("box %d was stopped %d times, want once", i, n)
		}
	}
	p.Reap()
}

// A switch can come in the moment between a parked box exiting and the pool noticing. It must not get
// that box: Checkout stops it, lends nothing and starts nothing in its place, as the switch makes its
// provider the active one. The factory then starts a cold box.
func TestWarmPoolNeverLendsABoxThatExited(t *testing.T) {
	spawned := &testBoxes{}
	p := NewWarmPool(true, spawned.spawn)
	dead := newTestBox("codex")
	dead.die()
	p.boxes["codex"] = dead.child // parked with no watch, so only Checkout can find it dead
	if c := p.Checkout("codex", "default", "img", ""); c != nil {
		t.Fatal("checkout lent a box that had exited")
	}
	if n := dead.stops.Load(); n != 1 {
		t.Fatalf("the box that exited was stopped %d times, want once", n)
	}
	if n := len(spawned.all()); n != 0 {
		t.Fatalf("checkout started %d boxes in place of the one that exited", n)
	}
	p.Reap()
}

// The session's own box can exit by itself and take the parked boxes with it, as the host stopping
// every box does. Each slot then still holds its dead box (its watch has not run, or it has none) or
// is empty because the watch's own fill failed while boxes could not start. The Rebalance that comes
// once the respawned box serves fills both: a dead box does not keep its slot.
func TestWarmPoolRefillsParkedBoxesThatDiedAfterARespawn(t *testing.T) {
	quick := warmQuickExit
	warmQuickExit = 0 // the boxes lived past their start
	t.Cleanup(func() { warmQuickExit = quick })
	spawned := &testBoxes{}
	var down atomic.Bool
	p := NewWarmPool(true, func(provider string) (*acpproxy.Child, error) {
		if down.Load() {
			return nil, errors.New("the container runtime is not answering")
		}
		return spawned.spawn(provider)
	})
	p.Rebalance("codex", []string{"claude"})
	grok := newTestBox("grok")
	p.boxes["grok"] = grok.child // parked with no watch: only a fill can find it dead

	down.Store(true)
	claude := spawned.all()[0]
	claude.die()
	grok.die()
	wait.For(t, "the watch to clear claude's slot", func() bool { return parkedBox(p, "claude") == nil })
	p.fills.Wait() // its fill failed
	down.Store(false)

	p.Rebalance("codex", []string{"claude", "grok"})
	for _, provider := range []string{"claude", "grok"} {
		if c := parkedBox(p, provider); c == nil || c.Exited() {
			t.Fatalf("%s holds %+v after the rebalance, want a running box", provider, c)
		}
	}
	for name, b := range map[string]*testBox{"claude": claude, "grok": grok} {
		if n := b.stops.Load(); n != 1 {
			t.Fatalf("%s's dead box was stopped %d times, want once", name, n)
		}
	}
	p.Reap()
}

// Replacing a box that exited is teardown and a fill like any other: Reap waits for its stop, and the
// pool it disabled starts nothing afterwards.
func TestWarmPoolReapWaitsForTheStopOfABoxThatExited(t *testing.T) {
	stopping, release := make(chan struct{}), make(chan struct{})
	spawned := &testBoxes{}
	p := NewWarmPool(true, spawned.spawn)
	p.Refill("codex")
	first := spawned.all()[0]
	first.child.Stop = func() {
		close(stopping)
		<-release
	}
	first.die()
	<-stopping
	reaped := make(chan struct{})
	go func() { p.Reap(); close(reaped) }()
	select {
	case <-reaped:
		t.Fatal("Reap returned while the stop of a box that exited was still running")
	case <-time.After(100 * time.Millisecond):
	}
	wait.For(t, "Reap to disable the pool", func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return !p.enabled
	})
	close(release)
	select {
	case <-reaped:
	case <-time.After(wait.Deadline):
		t.Fatal("Reap never returned after the box that exited was stopped")
	}
	if n := len(spawned.all()); n != 1 {
		t.Fatalf("the pool started %d boxes, want only the first: a reaped pool replaces nothing", n)
	}
}

// Parked boxes can exit while the pool drains, rebalances, lends and reaps all at once. Whoever takes
// a box from its slot stops it, so every box is stopped exactly once and nothing runs after Reap.
func TestWarmPoolStopsEveryBoxOnceWhenParkedBoxesExitMidTeardown(t *testing.T) {
	for range 50 {
		spawned := &testBoxes{}
		p := NewWarmPool(true, spawned.spawn)
		p.Refill("codex")
		p.Refill("claude")
		var lent *acpproxy.Child
		var all sync.WaitGroup
		for _, b := range spawned.all() {
			all.Go(b.die)
		}
		all.Go(p.Drain)
		all.Go(func() { p.Rebalance("codex", []string{"claude", "grok"}) })
		all.Go(func() { lent = p.Checkout("claude", "default", "img", "") })
		all.Wait()
		p.Reap()
		if lent != nil {
			lent.Stop() // the caller owns what it was lent
		}
		for i, b := range spawned.all() {
			if n := b.stops.Load(); n != 1 {
				t.Fatalf("box %d (%s) was stopped %d times, want once", i, b.child.Provider, n)
			}
		}
	}
}

func TestFocusSpareDropsAnOvertakenFill(t *testing.T) {
	started, finish, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var stopped atomic.Int32
	pool := NewWarmPool(true, func(provider string) (*acpproxy.Child, error) {
		close(started)
		<-finish
		return &acpproxy.Child{Provider: provider, Stop: func() { stopped.Add(1) }}, nil
	})
	go func() { defer close(done); pool.FocusSpare("codex") }()
	<-started
	pool.FocusSpare("")
	close(finish)
	<-done
	pool.Refill("codex")
	if stopped.Load() != 1 || pool.HasCandidate("codex") {
		t.Fatal("disabled spare was resurrected")
	}
	pool.Reap()
}
