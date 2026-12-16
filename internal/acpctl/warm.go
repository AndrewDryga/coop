package acpctl

import (
	"sync"
	"time"

	"github.com/AndrewDryga/coop/internal/acpproxy"
)

// warmQuickExits is how many parked boxes of one provider in a row may exit within warmQuickExit of
// parking before the pool stops replacing them: a box that cannot start would otherwise start again in
// a loop. The next Rebalance still tries once more.
const warmQuickExits = 3

// warmQuickExit is the time a parked box has to start before its exit no longer counts toward
// warmQuickExits. Starting can take minutes (the project's services, an image pull), so it is the bound
// the proxy gives a box to get ready (replayStartupGrace), not acpproxy.ChildStartWindow. A var, so
// tests can shrink it.
var warmQuickExit = 5 * time.Minute

// WarmPool keeps an already-initialized box warm per signed-in provider, so an ACP provider switch
// swaps to a hot adapter (paying only the proxy's replay) instead of cold-booting a container + node
// adapter (~5s). It lives entirely behind cmdACPSupervise's factory: the factory checks it out for a
// plain provider switch and cold-spawns otherwise, so the acpproxy contract is untouched and a miss
// falls back to a cold spawn. `spawn` is injected — the real one execs a `coop acp` inner for the
// provider's default target; tests pass a fake.
//
// The pool owns boxes, not the mutex: Child.Stop and Child.SetActive are injected callbacks that
// kill process groups and remove containers, so they always run with the lock released. Whoever
// takes a box out of its slot under the lock stops it or hands it on, so each box is stopped once.
type WarmPool struct {
	mu       sync.Mutex
	spawn    func(provider string) (*acpproxy.Child, error)
	boxes    map[string]*acpproxy.Child
	inflight map[string]bool // a spawn is in flight for this provider (don't double-spawn)
	quick    map[string]int  // this provider's parked boxes that exited soon after parking, in a row
	drained  uint64          // advanced by Drain; a fill it overtook spawns again
	focused  bool
	focus    string
	enabled  bool
	fills    sync.WaitGroup // in-flight Refills and evictions, so Reap drains them instead of racing them
	reap     sync.Once      // teardown runs once, however many exit paths reach it
}

func NewWarmPool(enabled bool, spawn func(provider string) (*acpproxy.Child, error)) *WarmPool {
	return &WarmPool{spawn: spawn, boxes: map[string]*acpproxy.Child{}, inflight: map[string]bool{}, quick: map[string]int{}, enabled: enabled}
}

// HasCandidate avoids proving an image and policy when there is no box to
// reuse. Checkout still validates the actual box under the lock.
func (p *WarmPool) HasCandidate(provider string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.boxes[provider] != nil
}

// Checkout pops and returns the warm box for provider when it runs on account (any account when
// account is empty) from image, the box image a cold start would use now, under policy, the network
// policy fingerprint a cold start would prove now ("" for an unfiltered session); otherwise nil. A box
// on another account stays parked — it is still the right box for a switch to its own account — but
// one from another image or policy is stopped: a rebuild or a newly approved policy made it stale,
// and it can serve no switch again. An image that cannot be told ("") reuses nothing and stops
// nothing. A box that already exited is stopped and not replaced, since the switch makes its provider
// the active one. The caller then OWNS a returned box, marked acpproxy.Child.Warm — the pool no longer
// tracks or reaps it.
func (p *WarmPool) Checkout(provider, account, image, policy string) *acpproxy.Child {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	c := p.boxes[provider]
	var stale *acpproxy.Child
	dead := false
	switch {
	case c == nil:
	case c.Exited(): // its watch has not cleared the slot yet
		stale, c, dead = c, nil, true
		delete(p.boxes, provider)
	case image == "":
		c = nil
	case c.Image != image || c.Policy != policy:
		stale, c = c, nil
		delete(p.boxes, provider)
	case account != "" && c.Account != account:
		c = nil
	default:
		delete(p.boxes, provider)
		delete(p.quick, provider) // it stayed up until a switch took it, so the exits in a row end here
	}
	if stale != nil {
		p.fills.Add(1) // Reap must not report teardown done while this stop is still running
	}
	p.mu.Unlock()
	if dead {
		acpproxy.Trace("warm pool: %s@%s exited while parked; not lent", stale.Provider, stale.Account)
	}
	if stale != nil {
		p.stop(stale)
		p.fills.Done()
	}
	if c != nil {
		c.Warm = true
		if c.SetActive != nil {
			c.SetActive(true)
		}
	}
	return c
}

// Refill spawns a warm box for provider and stores it — unless the pool is disabled, one is already
// held, or a spawn is already in flight. Synchronous (the spawn runs outside the lock); the caller
// runs it in a goroutine so warming never adds startup latency. A box spawned after the pool was
// reaped is Stopped rather than leaked, and Reap waits for that to finish.
func (p *WarmPool) Refill(provider string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	dead := p.boxes[provider]
	if !p.enabled || p.focused && p.focus != provider || p.inflight[provider] || dead != nil && !dead.Exited() {
		p.mu.Unlock()
		return
	}
	// A box that exited holds its slot until its watch runs, or for good if it has none: this fill
	// takes the slot, and the watch then finds it no longer there.
	delete(p.boxes, provider)
	p.inflight[provider] = true
	drained := p.drained
	// Registered under the same lock that guards `enabled`, so Reap can disable the pool and then
	// wait with no gap for a fill to slip through: a fill either hasn't passed the check above yet
	// (and will bail) or is already counted here.
	p.fills.Add(1)
	p.mu.Unlock()
	defer p.fills.Done()
	if dead != nil {
		acpproxy.Trace("warm pool: %s@%s exited while parked; starting another", dead.Provider, dead.Account)
		p.stop(dead)
	}

	var child *acpproxy.Child
	var err error
	for {
		child, err = p.spawn(provider)
		if err == nil && child != nil && child.SetActive != nil {
			child.SetActive(false) // park it — a foreign callback, so never under the lock
		}
		p.mu.Lock()
		overtaken := err == nil && child != nil && p.enabled && (!p.focused || p.focus == provider) && p.drained != drained
		if !overtaken {
			break // with the lock held
		}
		// A Drain started after this spawn: its box runs the replaced policy. The slot is still this
		// fill's (inflight), so it starts another under the current one instead of leaving it empty.
		drained = p.drained
		p.mu.Unlock()
		p.stop(child)
	}
	delete(p.inflight, provider)
	parked := ""
	if err == nil && child != nil && p.enabled && (!p.focused || p.focus == provider) {
		p.boxes[provider] = child
		p.watch(provider, child)
		parked = child.Provider + "@" + child.Account
		child = nil // ownership moved into the pool; there is nothing left for us to stop
	}
	p.mu.Unlock()
	if parked != "" {
		// Parked, not proven up: the box may still be starting. One that exits while parked is
		// replaced (watch); one that dies after a checkout, before it serves, is respawned cold.
		acpproxy.Trace("warm pool: %s parked", parked)
	}
	// A failed spawn leaves the slot empty (the factory cold-spawns on the next switch); one that
	// finished after Reap disabled the pool is stopped here rather than leaked. Nil-safe.
	p.stop(child)
}

// watch replaces c, just parked for provider, if it exits while still parked: a switch would take a
// dead box, and nothing would refill a slot it held. A box taken from its slot first — lent, drained,
// evicted or reaped — is the taker's to stop. The slot is refilled as any fill would refill it, until
// warmQuickExits of the provider's boxes in a row exited soon after parking. A child that cannot be
// watched (no WaitDone) is found dead only by the replay after a checkout. Called with p.mu held.
func (p *WarmPool) watch(provider string, c *acpproxy.Child) {
	if c.WaitDone == nil {
		return
	}
	parked := time.Now()
	go func() {
		<-c.WaitDone
		p.mu.Lock()
		if p.boxes[provider] != c {
			p.mu.Unlock()
			return
		}
		delete(p.boxes, provider)
		quick := 0
		if time.Since(parked) < warmQuickExit {
			quick = p.quick[provider] + 1
		}
		p.quick[provider] = quick
		p.fills.Add(1) // Reap must not report teardown done while this stop and refill still run
		p.mu.Unlock()
		defer p.fills.Done()
		if quick >= warmQuickExits {
			acpproxy.Trace("warm pool: %s@%s exited while parked, %d in a row within %s of parking; not replaced", c.Provider, c.Account, quick, warmQuickExit)
			p.stop(c)
			return
		}
		acpproxy.Trace("warm pool: %s@%s exited while parked; starting another", c.Provider, c.Account)
		p.stop(c)
		p.Refill(provider)
	}()
}

// Drain stops every parked box but keeps the pool open: the boxes it holds can serve no switch
// again — they run a network policy the session has replaced — and a fill already in flight starts
// its box again under the current one. Rebalance refills the rest. Synchronous, like Reap.
func (p *WarmPool) Drain() {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.drained++
	held := p.boxes
	p.boxes = map[string]*acpproxy.Child{}
	if len(held) == 0 { // nothing to stop, as after Reap: no count to add behind its Wait
		p.mu.Unlock()
		return
	}
	p.fills.Add(1) // Reap must not report teardown done while these stops are still running
	p.mu.Unlock()
	defer p.fills.Done()
	var stops sync.WaitGroup
	for _, c := range held {
		stops.Go(func() { p.stop(c) })
	}
	stops.Wait()
}

// FocusSpare is the desktop's single preferred alternative. Disable
// refills for displaced providers before stopping their parked boxes, so
// neither an exit watcher nor an in-flight refill can resurrect one.
func (p *WarmPool) FocusSpare(provider string) {
	p.mu.Lock()
	if !p.enabled {
		p.mu.Unlock()
		return
	}
	p.focused, p.focus = true, provider
	var old []*acpproxy.Child
	for key, child := range p.boxes {
		if key != provider {
			old = append(old, child)
			delete(p.boxes, key)
		}
	}
	p.fills.Add(1)
	p.mu.Unlock()
	defer p.fills.Done()
	for _, child := range old {
		p.stop(child)
	}
	if provider != "" {
		p.Refill(provider)
	}
}

// Rebalance keeps the pool at one box for each provider the session is not using: it stops a parked
// box for the provider that just became active — a spare nobody can switch to while it is the active
// one — and warms each of others, the providers a switch could go to next, including the one just
// left. Synchronous, like Refill; the caller runs it in a goroutine.
func (p *WarmPool) Rebalance(active string, others []string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	spare := p.boxes[active]
	delete(p.boxes, active)
	if spare != nil {
		p.fills.Add(1) // Reap must not report teardown done while this stop is still running
	}
	p.mu.Unlock()
	if spare != nil {
		p.stop(spare)
		p.fills.Done()
	}
	for _, provider := range others {
		if provider != active {
			p.Refill(provider)
		}
	}
}

// Reap stops every held box, disables the pool, and waits for every in-flight Refill (called on
// supervisor exit). The container itself is also caught by the supervisor's final exact-label
// removal; this closes the box's pipes/cidfile. Returning means nothing of the pool's is still
// running — a fill that spawned mid-teardown has already stopped its own child. Idempotent, and a
// second caller observes the same completed teardown rather than starting another.
func (p *WarmPool) Reap() {
	if p == nil {
		return
	}
	p.reap.Do(func() {
		p.mu.Lock()
		p.enabled = false
		held := p.boxes
		p.boxes = map[string]*acpproxy.Child{}
		p.mu.Unlock()
		// Parked boxes are independent runs — at most one per provider — so they stop together: a
		// filtered box's own teardown takes about two seconds, and the editor waits for all of them.
		var stops sync.WaitGroup
		for _, c := range held {
			stops.Go(func() { p.stop(c) })
		}
		stops.Wait()
		p.fills.Wait()
	})
}

func (p *WarmPool) stop(c *acpproxy.Child) {
	if c != nil && c.Stop != nil {
		c.Stop()
	}
}
