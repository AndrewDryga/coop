package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/ui"
)

const desktopSlotEnv = "COOP_DESKTOP_SPARE_SLOT"

type desktopSpareSlot struct{}

// A desktop launch can span several processes. Keep leases on the host,
// separate from project locks. Closing the owner (even on a crash) frees
// the slot. No PID file, heartbeat or guessed expiry is needed.
type desktopBudget struct {
	cfg      *config.Config
	dir      string
	pressure func() bool
}

func (a *app) desktopBudget() *desktopBudget {
	if os.Getenv("COOP_DESKTOP_STARTUP") != "1" && os.Getenv("COOP_DESKTOP_ACP") != "1" {
		return nil
	}
	if a.cfg == nil || a.cfg.ConfigDir == "" {
		return nil
	}
	dir := filepath.Join(a.cfg.ConfigDir, ".locks")
	if config.EnsurePrivateDir(dir) != nil {
		return nil
	}
	return &desktopBudget{cfg: a.cfg, dir: dir, pressure: desktopPressure}
}

// Shared while foreground work is starting. Background work probes with
// LOCK_EX, never holding that lock over a build or a container launch.
func (b *desktopBudget) foreground(how int) (func(), error) {
	f, err := os.OpenFile(filepath.Join(b.dir, "desktop-foreground.lock"), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(f.Fd()), how|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, err
	}
	return func() { _ = f.Close() }, nil
}

func (b *desktopBudget) busy() bool {
	release, err := b.foreground(syscall.LOCK_EX)
	if err != nil {
		return errors.Is(err, syscall.EWOULDBLOCK)
	}
	release()
	return false
}

func noLease() {}

// A task and Super Agent can start together even during the single spare
// launch. The shared marker prevents speculative launches passing queued work.
func (b *desktopBudget) start(ctx context.Context, step func(string)) (func(), error) {
	if b == nil {
		return noLease, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	leave, err := b.foreground(syscall.LOCK_SH)
	if err != nil {
		leave = noLease
	}
	for {
		if err := ctx.Err(); err != nil {
			leave()
			return nil, err
		}
		for _, slot := range []string{"first", "second", "third"} {
			release, _, err := b.cfg.TryLock("desktop-start", slot)
			if err == nil {
				return sync.OnceFunc(func() { release(); leave() }), nil
			}
			if !errors.Is(err, config.ErrLockHeld) {
				return sync.OnceFunc(leave), nil
			}
		}
		if step != nil {
			step("slot")
			step = nil
		}
		select {
		case <-ctx.Done():
			leave()
			return nil, ctx.Err()
		case <-time.After(75 * time.Millisecond):
		}
	}
}

func (a *app) desktopLaunch(spec *box.RunSpec) (func(), error) {
	if spec.ActivityRole == forkspace.ExecutionRoleWarm && os.Getenv(desktopSlotEnv) == "1" {
		return noLease, nil
	}
	b := a.desktopBudget()
	release, err := b.start(spec.Ctx, spec.OnSetupStep)
	if err != nil {
		return nil, err
	}
	// End queue timing before filesystem recovery or service preparation.
	if spec.OnSetupStep != nil {
		spec.OnSetupStep("box")
	}
	if b == nil {
		return noLease, nil
	}
	report := spec.OnRuntimeLaunch
	spec.OnRuntimeLaunch = func() {
		release()
		if report != nil {
			report()
		}
	}
	return release, nil
}

// Build the current inputs only after waiting. A manual request prevents
// automatic rebuilds and spare starts from racing it for the next slot.
func (b *desktopBudget) build(ctx context.Context, automatic bool) (func(), error) {
	if b == nil {
		return noLease, nil
	}
	if !automatic {
		if done, err := b.foreground(syscall.LOCK_SH); err == nil {
			defer done()
		}
	}
	reported := false
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !automatic || !b.busy() {
			release, _, err := b.cfg.TryLock("desktop-build", "build")
			if err == nil {
				return release, nil
			}
			if !errors.Is(err, config.ErrLockHeld) {
				return noLease, nil
			}
		}
		if !reported {
			ui.Note("Waiting for another project to finish starting or building…")
			reported = true
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}
