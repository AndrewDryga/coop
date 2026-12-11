package cli

import (
	"sync"
	"time"
)

// lateRoleWait bounds how long a role change waits for its box's record, and lateRoleEvery is how
// often it looks. A box writes its record a few seconds after it is spawned.
const (
	lateRoleWait  = 2 * time.Minute
	lateRoleEvery = 250 * time.Millisecond
)

// lateRole applies the newest role asked for an editor box. A session can take a warm box before the
// box has written its execution record, and the role change then has nothing to change: dropped, it
// left the box in use reading as standby for its whole life. So a change that fails is tried again
// until it is applied, a newer one replaces it, the box exits, or lateRoleWait passes.
type lateRole struct {
	mu    sync.Mutex
	gen   int
	every time.Duration // how often to look again; zero is lateRoleEvery
}

// set applies the role change apply makes, now or once it can. done closes when the box exits.
func (r *lateRole) set(done <-chan struct{}, apply func() error) {
	r.mu.Lock()
	r.gen++
	gen := r.gen
	err := apply()
	r.mu.Unlock()
	if err == nil {
		return
	}
	every := r.every
	if every <= 0 {
		every = lateRoleEvery
	}
	go func() {
		tick := time.NewTicker(every)
		defer tick.Stop()
		limit := time.NewTimer(lateRoleWait)
		defer limit.Stop()
		for {
			select {
			case <-done:
				return
			case <-limit.C:
				return
			case <-tick.C:
			}
			r.mu.Lock()
			if r.gen != gen { // a newer role was asked for, and it is that one's to apply
				r.mu.Unlock()
				return
			}
			err := apply()
			r.mu.Unlock()
			if err == nil {
				return
			}
		}
	}()
}
