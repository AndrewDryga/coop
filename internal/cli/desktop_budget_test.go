package cli

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/acpproxy"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
)

func TestDesktopStartupLeases(t *testing.T) {
	t.Setenv("COOP_DESKTOP_ACP", "")
	t.Setenv("COOP_DESKTOP_STARTUP", "")
	a := &app{cfg: &config.Config{ConfigDir: t.TempDir()}}
	if a.desktopBudget() != nil {
		t.Fatal("ordinary CLI got desktop scheduling")
	}
	t.Setenv("COOP_DESKTOP_STARTUP", "1")
	b := a.desktopBudget()
	b.pressure = func() bool { return false }
	second := a.desktopBudget()
	second.pressure = b.pressure
	lease := b.spare()
	if lease == nil {
		t.Fatal("idle host refused first spare")
	}
	defer lease.release()
	if second.spare() != nil {
		t.Fatal("overlapping spare launches")
	}
	// A single warmup leaves room for four interactive launches.
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	launched := false
	spec := box.RunSpec{Ctx: ctx, OnRuntimeLaunch: func() { launched = true }}
	release, err := a.desktopLaunch(&spec)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	var others []func()
	for i := 2; i <= 4; i++ {
		done, err := second.start(ctx, nil)
		if err != nil {
			t.Fatalf("spare blocked interactive start %d: %v", i, err)
		}
		defer done()
		others = append(others, done)
	}
	short, stop := context.WithTimeout(ctx, 20*time.Millisecond)
	defer stop()
	if _, err := second.start(short, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("sixth launch: %v", err)
	}
	// Release a slot while a selected child waits. It must stop reporting
	// queue time on admission, before the first helper has even started.
	var steps []string
	waiting := box.RunSpec{Ctx: ctx, OnSetupStep: func(step string) {
		steps = append(steps, step)
		if step == "slot" {
			others[0]()
		}
	}}
	done, err := a.desktopLaunch(&waiting)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	if !slices.Equal(steps, []string{"slot", "box"}) {
		t.Fatalf("queued start steps: %q", steps)
	}
	done()
	for _, finish := range others {
		finish()
	}
	lease.started()
	if second.spare() != nil {
		t.Fatal("foreground start lost priority")
	}
	spec.OnRuntimeLaunch()
	if !launched || second.busy() {
		t.Fatal("runtime callback or early release lost")
	}
	spare := second.spare()
	if spare == nil {
		t.Fatal("second spare blocked after launch")
	}
	defer spare.release()
	child := &acpproxy.Child{}
	spare.track(child)
	if b.spare() != nil {
		t.Fatal("more than two parked across projects")
	}
	child.SetActive(true)
	third := b.spare()
	if third == nil {
		t.Fatal("checkout kept a parked slot")
	}
	third.release()
	child.Stop()
	build, err := b.build(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	defer build()
	if second.spare() != nil {
		t.Fatal("spare raced a build")
	}
	short, stop2 := context.WithTimeout(ctx, 20*time.Millisecond)
	defer stop2()
	if _, err := second.build(short, true); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("overlapping builds: %v", err)
	}
	build()
	b.pressure = func() bool { return true }
	if b.spare() != nil {
		t.Fatal("spare launched under pressure")
	}
}

func TestDesktopFocusedBuildHasPriority(t *testing.T) {
	t.Setenv("COOP_DESKTOP_STARTUP", "1")
	a := &app{cfg: &config.Config{ConfigDir: t.TempDir()}}
	b := a.desktopBudget()
	launch, err := b.start(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer launch()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	if _, err := b.build(ctx, true); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("idle build passed a launch: %v", err)
	}
	ctx, cancel = context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	release, err := b.build(ctx, false)
	if err != nil {
		t.Fatalf("selected build waited behind a launch: %v", err)
	}
	release()
}

func TestDesktopSparePrefersRecentProvider(t *testing.T) {
	b := desktopBudget{dir: t.TempDir()}
	b.remember("codex")
	choices := []string{"claude", "codex"}
	now := time.Now()
	if got := b.preferred(choices, now); got != "codex" {
		t.Fatalf("recently used provider lost: %q", got)
	}
	if got := b.preferred(choices, now.Add(8*24*time.Hour)); got != "claude" {
		t.Fatalf("expired preference retained: %q", got)
	}
}
