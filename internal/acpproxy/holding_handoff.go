package acpproxy

import "sync"

// A holding child owns no running turn or service launch lock. Its output can leave the wire
// before its process stops, but it must remain owned through failed spawns, reload and shutdown.
type holdingRetirement struct {
	child *Child
	once  sync.Once
	done  chan struct{}
}

func (r *holdingRetirement) finished() bool {
	if r == nil {
		return true
	}
	select {
	case <-r.done:
		return true
	default:
		return false
	}
}

func (r *holdingRetirement) start() {
	if r == nil {
		return
	}
	r.once.Do(func() {
		go func() {
			Trace("holding box cleanup started")
			r.child.Stop()
			Trace("holding box cleanup finished")
			close(r.done)
		}()
	})
}

func (p *proxy) isRetiringHolding(child *Child) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.holdingRetired != nil && p.holdingRetired.child == child
}

func (p *proxy) startHoldingRetirement() *holdingRetirement {
	p.mu.Lock()
	r := p.holdingRetired
	p.mu.Unlock()
	r.start()
	return r
}

func (p *proxy) finishHoldingRetirement() {
	if r := p.startHoldingRetirement(); r != nil {
		<-r.done
	}
}
