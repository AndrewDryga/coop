package box

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/networkgateway"
	"github.com/AndrewDryga/coop/internal/runtime"
)

type cancelledVolumeDaemon struct {
	*filteredDaemonFixture
	cancel context.CancelFunc
}

func (d cancelledVolumeDaemon) CreateVolume(ctx context.Context, ref runtime.DockerRef) (runtime.DockerVolume, error) {
	volume, err := d.filteredDaemonFixture.CreateVolume(ctx, ref)
	d.cancel()
	return volume, err
}

func TestFilteredConfirmedVolumeSurvivesCallerCancellation(t *testing.T) {
	f, daemon := filteredFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.docker = cancelledVolumeDaemon{filteredDaemonFixture: daemon, cancel: cancel}
	if err := f.createVolume(ctx, "ipc"); !errors.Is(err, context.Canceled) {
		t.Fatal("successful create hid caller cancellation", err)
	}
	if gone, err := f.cleanup("launch_failed"); err != nil || !gone || len(daemon.volumes) != 0 {
		t.Fatal("cancelled create left cleanup debt", gone, err)
	}
}

func TestFilteredUnsubmittedCreationLeavesNoCleanupDebt(t *testing.T) {
	for _, role := range []string{"ipc", "observations", "controller", "guard", "agent"} {
		t.Run(role, func(t *testing.T) {
			f, d := filteredFixture(t)
			d.notAttempted = role
			_, err := f.launch(context.Background(), RunSpec{}, nil, nil, io.Discard, io.Discard)
			if !errors.Is(err, runtime.ErrDockerCreateNotAttempted) {
				t.Fatal("fixture did not stop before create submission", err)
			}
			gone, err := f.cleanup("launch_failed")
			if err != nil || !gone || len(d.volumes) != 0 || len(d.containers) != 0 {
				t.Fatal("unsubmitted create leaked runtime custody", gone, err)
			}
			record, err := f.store.Execution(f.record.ID)
			if err != nil || record.Receipt == nil || record.Receipt.Cleanup != "complete" {
				t.Fatal("unsubmitted create left a pending receipt", err)
			}
		})
	}
}

// One check short of the limit goes unanswered, as it does while Docker is slow under load, and the
// next one is answered: the work goes on. One more miss ends it (TestFilteredHealthLossCancelsAttachmentAndRemovesAgent).
func TestFilteredTransientHealthProbeDoesNotKillHealthyWork(t *testing.T) {
	f, d := filteredFixture(t)
	d.holdAgent, d.transientProbes = true, gatewayProbeFailureLimit-1
	d.probeRecovered = make(chan struct{}, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := f.launch(ctx, RunSpec{}, nil, nil, io.Discard, io.Discard); done <- err }()
	select {
	case <-d.probeRecovered:
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatal("cancellation was lost", err)
		}
	case err := <-done:
		t.Fatal("transient daemon loss killed healthy work", err)
	case <-ctx.Done():
		<-done
		t.Fatal("fixture health never recovered")
	}
	if gone, err := f.cleanup("cancelled"); err != nil || !gone || d.stopGrace["agent"] != 10 {
		t.Fatal("provider lost its bounded graceful stop", gone, err, d.stopGrace)
	}
}

// fastGatewayWatch shrinks the watch's tick, probe deadline and Docker patience for one test.
func fastGatewayWatch(t *testing.T, patience time.Duration) {
	tick, timeout, prior := gatewayWatchTick, gatewayProbeTimeout, gatewayDockerPatience
	gatewayWatchTick, gatewayProbeTimeout, gatewayDockerPatience = 5*time.Millisecond, 10*time.Millisecond, patience
	t.Cleanup(func() { gatewayWatchTick, gatewayProbeTimeout, gatewayDockerPatience = tick, timeout, prior })
}

func (d *filteredDaemonFixture) watchExecs() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(slices.DeleteFunc(slices.Clone(d.execs), func(verb string) bool { return verb != "watch" }))
}

// A loaded host once left Docker unable to answer the probe for about 20 s, and three missed checks
// ended a working agent mid-turn. Time out more probes than that limit before allowing recovery.
func TestFilteredSlowDockerDoesNotEndHealthyWork(t *testing.T) {
	const missedProbes = gatewayProbeFailureLimit + 2
	fastGatewayWatch(t, 5*time.Second)
	f, d := filteredFixture(t)
	d.holdAgent, d.watchTimeouts = true, missedProbes
	d.probeRecovered = make(chan struct{}, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := f.launch(ctx, RunSpec{}, nil, nil, io.Discard, io.Discard); done <- err }()
	select {
	case <-d.probeRecovered:
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatal("cancellation was lost", err)
		}
		if n := d.watchExecs(); n <= missedProbes {
			t.Fatalf("only %d probes ran, want %d timeouts followed by recovery", n, missedProbes)
		}
	case err := <-done:
		t.Fatal("a slow Docker ended healthy work", err)
	case <-ctx.Done():
		<-done
		t.Fatal("fixture health never recovered")
	}
	if gone, err := f.cleanup("cancelled"); err != nil || !gone {
		t.Fatal("cleanup", gone, err)
	}
}

// hostClock is the clock of a host that can sleep. A synctest bubble's clock stands for Go's
// monotonic clock, which stops while the host sleeps: Go reads mach_absolute_time on darwin and
// CLOCK_MONOTONIC on linux, and neither counts a suspension. slept is how far the wall clock has
// moved past it.
type hostClock struct{ slept time.Duration }

func (h *hostClock) wall() int64 { return time.Now().Add(h.slept).UnixNano() }

// watchProbes is Docker as the watch sees it: no networks of its own, listed at once or, when
// slowNetworks, only at the list's deadline, and each `coop-net watch` answered by probe, given the
// exec's number from 1.
type watchProbes struct {
	filteredDocker
	slowNetworks bool
	execs        int
	probe        func(ctx context.Context, n int) error
}

func (w *watchProbes) Networks(ctx context.Context) ([]runtime.DockerNetwork, error) {
	if w.slowNetworks {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return nil, nil
}

func (w *watchProbes) ExecRead(ctx context.Context, _ runtime.DockerRef, _ int, _ ...string) ([]byte, error) {
	w.execs++
	return nil, w.probe(ctx, w.execs)
}

// watchedRun is a filtered run with only what its watch reads: a fixed host topology, docker, and
// clock's wall time.
func watchedRun(t *testing.T, docker *watchProbes, clock *hostClock) *filteredExecution {
	t.Helper()
	host := func() ([]netip.Prefix, error) { return []netip.Prefix{netip.MustParsePrefix("192.0.2.1/32")}, nil }
	protected, _, err := filteredProtectedAddresses(nil, host)
	if err != nil {
		t.Fatal(err)
	}
	f := &filteredExecution{docker: docker, hostAddresses: host, protected: protected, wallClock: clock.wall}
	f.record.ID = "9b0bacec3bd3c2279b6d94ffd0d2df50"
	return f
}

// endedLine is the first line of a run the watch ended after failed probes: it names the run's record.
func endedLine(failed int) string {
	return fmt.Sprintf("the network gateway failed %d liveness checks in a row, so co:op ended the attempt; coop net inspect 9b0bacec shows why.", failed)
}

// unanswered is a probe Docker does not answer before its deadline.
func unanswered(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

// On 2026-12-11 a Mac slept for six hours, and seven seconds after it woke every filtered box of an
// editor session ended: "the network gateway failed 21 liveness checks in a row". Docker did not
// answer as the host went to sleep, in its dark wakes and in the first seconds after it woke, and the
// watch added those moments up into Docker's 3 minutes. Here Docker misses 40 probes, about 280 s of
// run time, with an hour's sleep during every fifth one, and then answers: the run goes on. Each wake
// starts Docker's patience again, whether the monotonic clock stood still in the sleep or ran on.
func TestFilteredWatchOutlivesAHostThatSlept(t *testing.T) {
	for _, tc := range []struct {
		name  string
		sleep func(*hostClock)
	}{
		{"monotonic clock stands still", func(h *hostClock) { h.slept += time.Hour }},
		{"monotonic clock runs on", func(*hostClock) { time.Sleep(time.Hour) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const night = 40
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				clock := &hostClock{}
				docker := &watchProbes{probe: func(ctx context.Context, n int) error {
					if n > night {
						if n == night+3 {
							cancel() // three answered probes after the wake
						}
						return nil
					}
					if n%5 == 0 {
						tc.sleep(clock) // the host sleeps while this probe is out
					}
					return unanswered(ctx)
				}}
				if err := watchedRun(t, docker, clock).watch(ctx, cancel); err != nil {
					t.Fatalf("the run ended after %d probes: %v", docker.execs, err)
				}
				if docker.execs != night+3 {
					t.Fatalf("the watch ran %d probes, want %d", docker.execs, night+3)
				}
			})
		})
	}
}

// Three probes in a row that `coop-net watch` failed (exit 3), or that found the guard not running,
// end the run, and a sleep between them changes nothing: it restarts only Docker's patience.
func TestFilteredWatchEndsTheRunOnThreeReportedFailures(t *testing.T) {
	down := exec.Command("sh", "-c", fmt.Sprintf("exit %d", networkgateway.WatchDownStatus)).Run()
	if runtime.ExitStatus(down) != networkgateway.WatchDownStatus {
		t.Fatal("no exit status to stand for `coop-net watch` finding the gateway down", down)
	}
	for _, tc := range []struct {
		name   string
		failed error
	}{
		{"gateway down", down},
		{"guard not running", errors.New("Docker evidence source unavailable")}, // runtime.Docker.ExecRead's words
	} {
		for _, slept := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/slept=%v", tc.name, slept), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					clock := &hostClock{}
					docker := &watchProbes{probe: func(_ context.Context, n int) error {
						if slept && n == 2 {
							clock.slept += time.Hour
						}
						return tc.failed
					}}
					err := watchedRun(t, docker, clock).watch(ctx, cancel)
					want := endedLine(gatewayProbeFailureLimit) + "\n"
					if err == nil || !strings.HasPrefix(err.Error(), want) || !errors.Is(err, tc.failed) {
						t.Fatalf("the run did not end on three failed checks: %v", err)
					}
					if docker.execs != gatewayProbeFailureLimit || ctx.Err() == nil {
						t.Fatalf("the run ended after %d probes (cancelled: %v), want %d", docker.execs, ctx.Err() != nil, gatewayProbeFailureLimit)
					}
				})
			})
		}
	}
}

// A Docker that does not answer ends the run once it has had 3 minutes of the host's run time,
// counted from the first miss since the host last woke. A turn slowed by a network list that takes its
// whole deadline is no sleep, nor is a wall clock set back, and a failure a probe reported before a
// sleep still counts.
func TestFilteredWatchGivesDockerThreeMinutesAwake(t *testing.T) {
	for _, tc := range []struct {
		name     string
		step     time.Duration // how far the wall clock moves during the tenth probe
		slow     bool          // each network list takes its whole deadline, so a turn takes 9 s
		reported bool          // the first probe finds the guard not running
	}{
		{name: "awake"},
		{name: "awake with slow network lists", slow: true},
		{name: "after a sleep", step: time.Hour},
		{name: "after a sleep that followed a reported failure", step: time.Hour, reported: true},
		{name: "wall clock set back", step: -time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				clock := &hostClock{}
				var since time.Time // the end of the first failed probe since the host last woke
				var missed int      // the probes Docker left unanswered since then
				docker := &watchProbes{slowNetworks: tc.slow, probe: func(ctx context.Context, n int) error {
					if n > 1000 {
						cancel() // the run should have ended long before
						return nil
					}
					if n == 10 {
						clock.slept += tc.step
						if tc.step > 0 {
							since, missed = time.Time{}, 0 // the host woke while this probe was out
						}
					}
					var err error
					if n == 1 && tc.reported {
						err = errors.New("Docker evidence source unavailable") // runtime.Docker.ExecRead's words
					} else {
						err, missed = unanswered(ctx), missed+1
					}
					if since.IsZero() {
						since = time.Now()
					}
					return err
				}}
				err := watchedRun(t, docker, clock).watch(ctx, cancel)
				waited, counted := time.Since(since), missed
				if tc.reported {
					counted++
				}
				first, rest, _ := strings.Cut(fmt.Sprint(err), "\n")
				want := endedLine(counted)
				if first != want || !strings.Contains(rest, "deadline exceeded") {
					t.Fatalf("an unanswering Docker ended the run with %q, want %q", err, want)
				}
				// The first miss that finds the patience spent ends the run, within one more turn.
				turn := gatewayWatchTick + filteredTopologyTimeout + gatewayProbeTimeout
				if waited < gatewayDockerPatience || waited >= gatewayDockerPatience+turn {
					t.Fatalf("the run ended %v after the first miss since the host last woke, want %v to %v", waited, gatewayDockerPatience, gatewayDockerPatience+turn)
				}
			})
		})
	}
}

// A watched box costs one exec a tick: `coop-net watch` answers the probe and carries the snapshot.
// A tick whose snapshot is lost is still a passed probe, so it neither ends the run nor costs a
// second exec.
func TestFilteredWatchUsesOneExecPerTick(t *testing.T) {
	for _, lost := range []bool{false, true} {
		t.Run(map[bool]string{false: "observed", true: "observation lost"}[lost], func(t *testing.T) {
			f, d := filteredFixture(t)
			d.holdAgent, d.observationLost = true, lost
			d.probeRecovered = make(chan struct{}, 1)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() { _, err := f.launch(ctx, RunSpec{}, nil, nil, io.Discard, io.Discard); done <- err }()
			for ticks := 0; ticks < 3; {
				select {
				case <-d.probeRecovered:
					d.mu.Lock()
					ticks = slices.Index(d.execs, "watch") + 1
					if ticks > 0 {
						ticks = len(d.execs) - ticks + 1
					}
					d.mu.Unlock()
				case err := <-done:
					t.Fatal("the watched run ended", err)
				case <-ctx.Done():
					t.Fatal("the watch never ticked three times")
				}
			}
			cancel()
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Fatal("cancellation was lost", err)
			}
			d.mu.Lock()
			defer d.mu.Unlock()
			first := slices.Index(d.execs, "watch")
			if steady := d.execs[first:]; slices.ContainsFunc(steady, func(verb string) bool { return verb != "watch" }) {
				t.Fatalf("the watch ran more than one exec a tick: %v", steady)
			}
		})
	}
}

// A topology the run cannot follow still ends it: an unreadable or empty host inventory, a kernel
// update the controller refuses, or an envelope past the qualified cap. Growth that CAN be applied
// is covered by the tests below.
func TestFilteredHostTopologyDriftRemainsFailClosed(t *testing.T) {
	for _, kind := range []string{"unavailable", "empty", "refused", "capped"} {
		t.Run(kind, func(t *testing.T) {
			f, d := filteredFixture(t)
			if err := f.reconcileTopology(context.Background()); err != nil {
				t.Fatal("initial fixture topology", err)
			}
			installed := slices.Clone(f.protected)
			failure := errors.New("fixture host inventory unavailable")
			f.hostAddresses = func() ([]netip.Prefix, error) {
				switch kind {
				case "unavailable":
					return nil, failure
				case "empty":
					return nil, nil
				case "capped":
					var many []netip.Prefix
					for i := 0; i <= networkgateway.MaxProtectedRanges; i++ {
						many = append(many, netip.PrefixFrom(netip.AddrFrom4([4]byte{198, 51, byte(i / 256), byte(i % 256)}), 32))
					}
					return many, nil
				}
				return []netip.Prefix{netip.MustParsePrefix("192.0.2.1/32"), netip.MustParsePrefix("192.0.2.2/32")}, nil
			}
			if kind == "refused" {
				d.applyErr = errors.New("fixture nft refused the element")
			}
			err := f.reconcileTopology(context.Background())
			if err == nil {
				t.Fatal("unreconcilable topology was ignored")
			}
			if kind == "refused" && !strings.Contains(err.Error(), "192.0.2.2/32") {
				t.Fatal("refusal does not name the address", err)
			}
			if !slices.Equal(f.protected, installed) {
				t.Fatal("a failed reconciliation changed the recorded envelope")
			}
			_, err = f.launch(context.Background(), RunSpec{}, nil, nil, io.Discard, io.Discard)
			if err == nil || f.startAttempted {
				t.Fatal("unreconcilable topology started workload", err)
			}
			if gone, err := f.cleanup("launch_failed"); err != nil || !gone || len(d.containers) != 0 || len(d.volumes) != 0 {
				t.Fatal("topology refusal lost cleanup", err)
			}
		})
	}
}

// A run that ends while a new host address is being added does not report the cancelled update as
// a protection failure: the watch ends quietly, as it does for a cancelled probe.
func TestFilteredWatchEndingDuringGrowthIsNotAFailure(t *testing.T) {
	f, d := filteredFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f.hostAddresses = func() ([]netip.Prefix, error) {
		cancel() // the workload exits in the middle of this tick
		return []netip.Prefix{netip.MustParsePrefix("192.0.2.1/32"), netip.MustParsePrefix("192.0.2.2/32")}, nil
	}
	d.applyErr = context.Canceled
	if err := f.watch(ctx, cancel); err != nil {
		t.Fatalf("a run that ended mid-update reported %v", err)
	}
}

// A new host address is added to the live kernel set and the record, and the run goes on.
func TestFilteredNewHostAddressGrowsProtectionInPlace(t *testing.T) {
	f, d := filteredFixture(t)
	seeded := slices.Clone(f.protected)
	added := netip.MustParsePrefix("192.0.2.2/32")
	f.hostAddresses = func() ([]netip.Prefix, error) {
		return []netip.Prefix{netip.MustParsePrefix("192.0.2.1/32"), added}, nil
	}
	if err := f.reconcileTopology(context.Background()); err != nil {
		t.Fatal("a new host address ended the run instead of growing its protection", err)
	}
	want := "/usr/sbin/nft " + protectedSetUpdate(append(slices.Clone(seeded), added))
	if len(d.applied) != 1 || d.applied[0] != want {
		t.Fatalf("kernel update = %v, want exactly %q", d.applied, want)
	}
	if !slices.Contains(f.protected, added) || len(f.protected) != len(seeded)+1 {
		t.Fatal("grown envelope lost an address", f.protected)
	}
	for _, prior := range seeded {
		if !slices.Contains(f.protected, prior) {
			t.Fatal("growth dropped an installed prefix", prior)
		}
	}
	record, err := f.store.Execution(f.record.ID)
	if err != nil || !slices.Contains(record.Protected, added) {
		t.Fatal("grown envelope was not recorded for a later `why`", err, record.Protected)
	}
	if _, err := f.store.RecordProtected(context.Background(), record.ID, record.Revision, seeded); err == nil {
		t.Fatal("the recorded envelope shrank")
	}
	if err := f.reconcileTopology(context.Background()); err != nil || len(d.applied) != 1 {
		t.Fatal("an unchanged topology re-rendered the set", err, d.applied)
	}
	code, err := f.launch(context.Background(), RunSpec{}, nil, nil, io.Discard, io.Discard)
	if err != nil || code != 7 || len(d.applied) != 1 {
		t.Fatal("grown protection stopped normal work", code, err, d.applied)
	}
	if gone, err := f.cleanup("exited"); err != nil || !gone || len(d.containers) != 0 || len(d.volumes) != 0 {
		t.Fatal("growth lost cleanup", err)
	}
}

// Another filtered run's network is a subnet AND a gateway; both are protected, not just the host
// address OrbStack adds for it.
func TestFilteredNewRuntimeNetworkGrowsProtectionInPlace(t *testing.T) {
	f, d := filteredFixture(t)
	d.extraNetworks = []runtime.DockerNetwork{{Name: "coop-net-other", Subnets: []netip.Prefix{netip.MustParsePrefix("192.168.166.0/24")},
		Gateways: []netip.Addr{netip.MustParseAddr("192.168.166.1")}}}
	if err := f.reconcileTopology(context.Background()); err != nil {
		t.Fatal("a new runtime network ended the run", err)
	}
	if len(d.applied) != 1 || !strings.Contains(d.applied[0], "192.168.166.0/24") || !strings.Contains(d.applied[0], "192.168.166.1/32") {
		t.Fatalf("kernel update = %v, want the new subnet and its gateway", d.applied)
	}
	if !slices.Contains(f.protected, netip.MustParsePrefix("192.168.166.0/24")) || !slices.Contains(f.protected, netip.MustParsePrefix("192.168.166.1/32")) {
		t.Fatal("grown envelope lacks the new network", f.protected)
	}
}

// The gateway drops IPv6 outright, so a new IPv6 address (a rotating privacy address, a VPN) is
// recorded and needs no kernel update — and must not end the run.
func TestFilteredNewIPv6HostAddressNeedsNoKernelUpdate(t *testing.T) {
	f, d := filteredFixture(t)
	added := netip.MustParsePrefix("2001:db8::1/128")
	f.hostAddresses = func() ([]netip.Prefix, error) {
		return []netip.Prefix{netip.MustParsePrefix("192.0.2.1/32"), added}, nil
	}
	if err := f.reconcileTopology(context.Background()); err != nil || len(d.applied) != 0 {
		t.Fatal("an IPv6 address ended the run or touched the IPv4 set", err, d.applied)
	}
	if !slices.Contains(f.protected, added) {
		t.Fatal("new IPv6 address was not recorded", f.protected)
	}
	if err := f.reconcileTopology(context.Background()); err != nil || len(d.applied) != 0 {
		t.Fatal("recorded IPv6 address was reported again", err, d.applied)
	}
}

// The watch grows the envelope under live work, through the controller, without stopping the box.
func TestFilteredWatchGrowsProtectionWhileWorkRuns(t *testing.T) {
	f, d := filteredFixture(t)
	d.holdAgent = true
	added := netip.MustParsePrefix("192.0.2.9/32")
	var grow atomic.Bool
	f.hostAddresses = func() ([]netip.Prefix, error) {
		host := []netip.Prefix{netip.MustParsePrefix("192.0.2.1/32")}
		if grow.Load() {
			host = append(host, added)
		}
		return host, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := f.launch(ctx, RunSpec{}, nil, nil, io.Discard, io.Discard); done <- err }()
	<-d.attached
	grow.Store(true)
	deadline := time.Now().Add(10 * time.Second)
	for {
		d.mu.Lock()
		applied := len(d.applied)
		d.mu.Unlock()
		if applied == 1 {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			<-done
			t.Fatal("the watch never grew the protected set")
		}
		time.Sleep(50 * time.Millisecond)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal("growth changed the run's outcome", err)
	}
	if !strings.Contains(d.applied[0], added.String()) || !slices.Contains(f.protected, added) {
		t.Fatal("grown envelope lacks the address the watch saw", d.applied, f.protected)
	}
	// The watch applies the kernel rule first and records it after, so the record can trail the
	// applied rule by a moment: CI read it in between once (2026-10-12) and failed.
	for {
		record, err := f.store.Execution(f.record.ID)
		if err == nil && slices.Contains(record.Protected, added) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("watch growth was not recorded", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if gone, err := f.cleanup("cancelled"); err != nil || !gone {
		t.Fatal("growth lost cleanup", gone, err)
	}
}

// A run that ends between the kernel update and its record still records the address: the
// kernel refuses it and no later tick would record it again (CI lost it once, 2026-10-19).
func TestFilteredWatchRecordsGrowthWhenTheRunEndsAtThatMoment(t *testing.T) {
	f, d := filteredFixture(t)
	d.holdAgent = true
	added := netip.MustParsePrefix("192.0.2.9/32")
	var grow atomic.Bool
	f.hostAddresses = func() ([]netip.Prefix, error) {
		host := []netip.Prefix{netip.MustParsePrefix("192.0.2.1/32")}
		if grow.Load() {
			host = append(host, added)
		}
		return host, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := f.launch(ctx, RunSpec{}, nil, nil, io.Discard, io.Discard); done <- err }()
	<-d.attached
	d.mu.Lock()
	d.onApply = cancel
	d.mu.Unlock()
	grow.Store(true)
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal("the run did not end when it was cancelled", err)
	}
	record, err := f.store.Execution(f.record.ID)
	if err != nil || !slices.Contains(record.Protected, added) {
		t.Fatal("the address the kernel refuses is missing from the record", record.Protected, err)
	}
	if gone, err := f.cleanup("cancelled"); err != nil || !gone {
		t.Fatal("growth lost cleanup", gone, err)
	}
}

func TestFilteredRemovedHostAddressKeepsOriginalProtection(t *testing.T) {
	f, d := filteredFixture(t)
	seeded := len(f.protected)
	removed := netip.MustParsePrefix("192.0.2.2/32")
	f.protected = append(f.protected, removed)
	f.hostAddresses = func() ([]netip.Prefix, error) { return []netip.Prefix{netip.MustParsePrefix("192.0.2.1/32")}, nil }
	if err := f.reconcileTopology(context.Background()); err != nil {
		t.Fatal("removing an address falsely weakened the retained deny set", err)
	}
	if len(f.protected) != seeded+1 || !slices.Contains(f.protected, removed) || len(d.applied) != 0 {
		t.Fatal("topology check changed installed protection", f.protected, d.applied)
	}
	f.hostAddresses = func() ([]netip.Prefix, error) { return append([]netip.Prefix{}, f.protected...), nil }
	if err := f.reconcileTopology(context.Background()); err != nil {
		t.Fatal("original protected address could not reappear", err)
	}
	code, err := f.launch(context.Background(), RunSpec{}, nil, nil, io.Discard, io.Discard)
	if err != nil || code != 7 {
		t.Fatal("safe interface removal stopped normal work", code, err)
	}
	if gone, err := f.cleanup("exited"); err != nil || !gone || len(d.containers) != 0 || len(d.volumes) != 0 {
		t.Fatal("interface removal lost cleanup", err)
	}
}

func TestFilteredDuplicateHardeningCannotCauseFalseRefusal(t *testing.T) {
	f, d := filteredFixture(t)
	options := []string{"--cap-drop", "ALL", "--security-opt", "no-new-privileges"}
	code, err := f.launch(context.Background(), RunSpec{}, options, nil, io.Discard, io.Discard)
	if err != nil || code != 7 {
		t.Fatal("equivalent duplicate hardening was rejected", code, err)
	}
	if len(d.containers[f.ref("agent").Name].CapDrop) != 2 {
		t.Fatal("fixture normalized away the adversarial daemon shape")
	}
	if gone, err := f.cleanup("exited"); err != nil || !gone {
		t.Fatal("cleanup", err)
	}
}

func TestFilteredNamedVolumesAreAdmittedOnlyAfterExposureInspection(t *testing.T) {
	cfg := &config.Config{BaseImage: "base", HomeInBox: "/home/node"}
	spec := RunSpec{Image: "base", Repo: t.TempDir(), Homes: true, Cache: true, cacheVolume: "coop-cache-r-12345678"}
	options := assembleOptions(cfg, false, spec, nil, "", "", spec.Repo, ttyNone, false, nil, nil, nil, nil, nil, "", "")
	joined := strings.Join(options, " ")
	if !strings.Contains(joined, "coop-cache-r-12345678:") {
		t.Fatal("ordinary named volumes disappeared from the workload plan", joined)
	}
	// A daemon-managed volume has no host path to expose, so it is admitted.
	f, d := filteredFixture(t)
	plan := []string{"-v", "coop-cache-r-12345678:/home/node/.cache"}
	if err := f.validateMounts(plan, nil, nil); err != nil {
		t.Fatal("managed named volume refused", err)
	}
	if !slices.Contains(d.log, "volume-exposure") {
		t.Fatal("named volumes were admitted without inspecting the daemon")
	}
	// A local-driver volume backed by a host path inside the project is a way
	// back into agent-writable storage; refuse it rather than bind it blind.
	f, _ = filteredFixture(t)
	nested := filepath.Join(f.record.Project, "cache")
	if err := os.MkdirAll(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	f.docker.(*filteredDaemonFixture).volumeExposure = runtime.VolumeExposure{Sources: []string{nested}, BindSources: []string{nested}}
	if err := f.validateMounts(plan, nil, nil); err == nil {
		t.Fatal("named volume rooted in agent-writable storage was admitted")
	}
}

func TestFilteredReadinessPreservesCallerCancellation(t *testing.T) {
	for _, expired := range []bool{false, true} {
		f, _ := filteredFixture(t)
		ctx, cancel := context.WithCancel(context.Background())
		want := context.Canceled
		if expired {
			cancel()
			ctx, cancel = context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
			want = context.DeadlineExceeded
		} else {
			cancel()
		}
		err := f.waitReady(ctx)
		cancel()
		if !errors.Is(err, want) {
			t.Fatal("readiness hid caller cancellation", err)
		}
		// A stop is only an interruption, which an editor child keeps quiet (a warm box its session
		// stopped printed "✗ network gateway did not become ready"); running out of time is a
		// gateway that did not start, and says so.
		gatewayFailure := strings.Contains(err.Error(), "network gateway did not become ready")
		if Interrupted(err) == expired || gatewayFailure != expired {
			t.Fatalf("expired=%v: readiness error %q, Interrupted=%v", expired, err, Interrupted(err))
		}
	}
}

// A repository-writable review (signoff.writes: repo) keeps its task queues read-only through a
// private snapshot of each one. A filtered run makes that snapshot among the run's generated files, so
// the launch plan must admit it as one: before, the plan refused it as a mount inside coop's network
// records, and the review box never started.
func TestFilteredRepositoryWritableReviewMountsItsQueueSnapshot(t *testing.T) {
	f, _ := filteredFixture(t)
	repo := f.record.Project
	queue := filepath.Join(repo, ".agent", "tasks")
	writeCopyFixture(t, filepath.Join(queue, "99_done", "subject", "task.md"), "# Subject\n")
	protected, snapshots, err := repoReadOnlyPathMounts(t.Context(), repo, "/workspace", []string{queue}, f.runfiles, []string{"subject"})
	if err != nil || len(protected) != 1 {
		t.Fatalf("queue snapshot = %v, %v", protected, err)
	}
	t.Cleanup(func() {
		for _, dir := range snapshots {
			_ = os.RemoveAll(dir)
		}
	})
	mounts := append([]Mount{{Kind: Bind, Source: repo, Target: "/workspace"}}, protected...)
	spec := RunSpec{Image: f.image, Repo: repo, Workdir: "/workspace"}
	options := assembleOptions(&config.Config{HomeInBox: "/home/node"}, false, spec, mounts, "", "", "/workspace", ttyNone, false, nil, nil, nil, nil, nil, "", "")
	// Run adds these directories to tmpDirs, every one of which a filtered launch admits as generated.
	if err := f.validateMounts(options, nil, snapshots); err != nil {
		t.Fatalf("filtered plan refused the review's read-only queue snapshot: %v\n%q", err, options)
	}
	if !slices.Contains(options, protected[0].Source+":/workspace/.agent/tasks:ro") {
		t.Fatalf("the task queue is not mounted read-only from its snapshot: %q", options)
	}
}

// A Docker client that fails at once, without running coop-net watch to its own verdict, exits 1:
// that is Docker's trouble, waited out like a slow answer. Only coop-net watch's WatchDownStatus
// counts toward the three-check limit.
func TestFilteredWatchCountsOnlyTheGatewaysOwnDownStatus(t *testing.T) {
	for _, tc := range []struct {
		status int
		ends   bool
	}{{1, false}, {networkgateway.WatchDownStatus, true}} {
		t.Run(fmt.Sprint(tc.status), func(t *testing.T) {
			fastGatewayWatch(t, time.Hour)
			f, d := filteredFixture(t)
			d.holdAgent, d.watchExit = true, tc.status
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_, err := f.launch(ctx, RunSpec{}, nil, nil, io.Discard, io.Discard)
			ended := err != nil && strings.Contains(err.Error(), "liveness checks in a row")
			if ended != tc.ends {
				t.Fatalf("exit status %d: ended=%v (%v), want %v", tc.status, ended, err, tc.ends)
			}
			if !tc.ends && d.watchExecs() <= gatewayProbeFailureLimit {
				t.Fatalf("only %d probes ran; the run should have outlived %d failed checks", d.watchExecs(), gatewayProbeFailureLimit)
			}
			_, _ = f.cleanup("runtime_failed")
		})
	}
}
