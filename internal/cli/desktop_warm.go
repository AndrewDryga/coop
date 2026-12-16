package cli

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/AndrewDryga/coop/internal/acpctl"
	"github.com/AndrewDryga/coop/internal/acpproxy"
	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/config"
)

// A spare is a real box until it is stopped or checked out. Bound both
// the launch burst (one) and the total number parked (two) across projects.
type desktopSpare struct {
	started    func()
	checkedOut func()
}

func (b *desktopBudget) spare() *desktopSpare {
	if b.busy() || b.pressure() {
		return nil
	}
	probe, _, err := b.cfg.TryLock("desktop-build", "build")
	if err != nil {
		return nil
	}
	defer probe()
	start, _, err := b.cfg.TryLock("desktop-start", "second")
	if err != nil {
		return nil
	}
	for _, slot := range []string{"first", "second"} {
		release, _, err := b.cfg.TryLock("desktop-spare", slot)
		if err == nil {
			return &desktopSpare{sync.OnceFunc(start), sync.OnceFunc(release)}
		}
	}
	start()
	return nil
}

func (s *desktopSpare) release() {
	s.started()
	s.checkedOut()
}

func (s *desktopSpare) track(child *acpproxy.Child) {
	if child == nil {
		s.release()
		return
	}
	active, stop := child.SetActive, child.Stop
	child.SetActive = func(on bool) {
		if on {
			s.checkedOut()
		}
		if active != nil {
			active(on)
		}
	}
	child.Stop = func() {
		defer s.release()
		if stop != nil {
			stop()
		}
	}
	// spawnBox returns before the Docker work starts. Hold the start
	// lease until the existing runtime-launch marker or process exit.
	if child.Launched == nil || child.WaitDone == nil {
		s.started()
		return
	}
	go func() {
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		defer s.started()
		for !child.Launched() {
			select {
			case <-child.WaitDone:
				return
			case <-tick.C:
			}
		}
	}()
}

// Only fixed provider names enter the private history. No task, conversation,
// credential, model or project path is shared between supervisors.
func (b *desktopBudget) remember(provider string) {
	if _, ok := agents.Get(provider); ok {
		_ = config.WriteFileAtomic(filepath.Join(b.dir, "desktop-used-"+provider), nil)
	}
}

func (b *desktopBudget) preferred(candidates []string, now time.Time) string {
	// Registry order breaks a tie when no alternative was used recently.
	if len(candidates) == 0 {
		return ""
	}
	pick := candidates[0]
	newest := now.Add(-7 * 24 * time.Hour)
	for _, provider := range candidates {
		if info, err := os.Stat(filepath.Join(b.dir, "desktop-used-"+provider)); err == nil && info.ModTime().After(newest) && !info.ModTime().After(now) {
			newest, pick = info.ModTime(), provider
		}
	}
	return pick
}

// The scheduler runs only after the first prompt. Never put a switch,
// prompt or provider reply behind a spare build, stop or disk operation.
type desktopWarmer struct {
	budget   *desktopBudget
	changed  chan struct{}
	retry    atomic.Bool
	prompted atomic.Int64
}

func (w *desktopWarmer) notify() {
	select {
	case w.changed <- struct{}{}:
	default:
	}
}

func (w *desktopWarmer) run(ctx context.Context, pool *acpctl.WarmPool, ctrl *acpctl.Control, waiting func() bool) {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	var seen int64
	var previous string
	for {
		fresh := false
		select {
		case <-ctx.Done():
			return
		case <-w.changed:
			fresh = true
		case <-tick.C:
		}
		prompted := w.prompted.Load()
		if prompted == 0 {
			continue
		}
		active := ctrl.LeadProvider()
		if seen != prompted {
			w.budget.remember(active)
			seen = prompted
		}
		var want string
		if time.Since(time.Unix(0, prompted)) < 10*time.Minute && !waiting() && !w.budget.pressure() {
			want = w.budget.preferred(ctrl.SpawnableProviders(active), time.Now())
		}
		retry := w.retry.Swap(false)
		if want != previous || fresh || retry {
			previous = want
			pool.FocusSpare(want)
		}
	}
}
