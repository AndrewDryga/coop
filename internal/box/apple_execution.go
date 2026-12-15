package box

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/networkgateway"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/runtime"
)

const appleRunLabel = "coop.apple.network"

type appleExecution struct {
	services *appleServiceScope
	guest    string
	store    *networkstate.Store
	record   networkstate.Execution
	meter    *networkgateway.AppleMeter
	stop     chan struct{}
	done     chan error
}

type appleBoundary struct {
	protected []netip.Prefix
	services  []networkstate.ServiceAddress
}

func (a *appleAdmission) observe(ctx context.Context, rt runtime.Runtime, spec *RunSpec, policy egress.Snapshot) (*appleExecution, error) {
	if a == nil {
		return nil, errors.New("filtered Apple execution needs VM admission")
	}
	id, root, err := rt.AppleIdentity(ctx)
	if err != nil {
		return nil, err
	}
	c := spec.CapturedEgress
	host, _ := thisHost()
	base := strings.TrimPrefix(c.QualificationID, appleQualification)
	plan := networkstate.ExecutionSpec{Host: host, Project: c.Project, PolicyFingerprint: policy.Fingerprint,
		Runtime: "container", DaemonID: id, Endpoint: root, ClientImage: base, GatewayImage: a.initID,
		SessionID: c.SessionID, AttemptID: c.AttemptID, JobDigest: c.JobDigest, LaunchAgent: spec.Agent, Protected: a.protected, Services: a.services}
	if s := spec.appleServices; s != nil {
		plan.AppleLaunch, plan.AppleProject = s.launch, s.project
	}
	if spec.ExpectedImageID != base {
		plan.ProjectImage = spec.ExpectedImageID
	}
	r, err := c.Store.CreateAppleExecution(ctx, plan, appleBase(), baseDefHash())
	if err != nil {
		return nil, err
	}
	spec.lifeline.network(r.ID)
	spec.ExtraArgs = append(spec.ExtraArgs, "--name", r.Resources[0].Name, "--label", appleRunLabel+"="+r.ID)
	if spec.appleMeter == nil {
		spec.appleMeter, err = networkgateway.NewAppleMeter(r.Snapshot, policy, a.protected...)
	}
	if err != nil {
		return nil, err
	}
	for _, binding := range a.services {
		spec.appleMeter.BindAppleService(binding.Name, binding.Address)
	}
	a.execution = &appleExecution{services: spec.appleServices, guest: filepath.Join(a.dir, "sample"), store: c.Store, record: r, meter: spec.appleMeter}
	return a.execution, nil
}

func (e *appleExecution) sample(ctx context.Context, terminal bool) error {
	r := e.record
	snap := e.meter.Sample(r.Snapshot, terminal)
	raw, err := os.ReadFile(e.guest)
	if err != nil {
		return err
	}
	var bindings []networkgateway.ServiceBinding
	for _, service := range r.Services {
		bindings = append(bindings, networkgateway.ServiceBinding{Name: service.Name, Address: service.Address, RuleID: service.RuleID})
	}
	if err = e.meter.ApplyAppleGuest(&snap, raw, bindings...); err != nil {
		return err
	}
	next, err := e.store.AcceptSnapshot(ctx, r.ID, r.Revision, snap)
	if err == nil {
		e.record = next
	}
	return err
}

// The guest waits for this checkpoint before starting the entry point.
// One writer advances the sequence until the supervisor joins it at exit.
func (e *appleExecution) start(ctx context.Context, stopWorkload context.CancelFunc) error {
	if err := e.sample(ctx, false); err != nil {
		return err
	}
	next, err := e.store.RecordWorkloadStarted(ctx, e.record.ID, e.record.Revision)
	if err != nil {
		return err
	}
	e.record = next
	e.stop = make(chan struct{})
	e.done = make(chan error, 1)
	go func() {
		ticker := time.NewTicker(networkgateway.ObservationInterval)
		defer ticker.Stop()
		for {
			select {
			case <-e.stop:
				e.done <- nil
				return
			case <-ticker.C:
				sample, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				err := e.sample(sample, false)
				cancel()
				if err != nil {
					// finish joins this observer only after the workload returns.
					// Stop it now so a long-running job cannot outlive observation.
					stopWorkload()
					e.done <- fmt.Errorf("network observation stopped on Apple Container: %w", err)
					return
				}
			}
		}
	}()
	return nil
}

func (e *appleExecution) finish(rt runtime.Runtime, cancelled bool, runErr error) error {
	var sampleErr error
	if e.stop != nil {
		close(e.stop)
		sampleErr = <-e.done
	}
	if e.services != nil {
		e.services.closeProxies()
	}
	closeErr := e.meter.Close()
	// A busy Apple store can queue removals behind an image export.
	// Keep time for an independent inventory and the final receipt.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute+30*time.Second)
	defer cancel()
	// A lost observation or an unavailable store must not leave a
	// running workload. Only evidence persisted after removal can seal it.
	evidence, openErr := networkstate.OpenEvidence(e.store.Path(), nil)
	if openErr == nil {
		defer evidence.Close()
	} else {
		evidence = nil
	}
	r, cleanupErr := settleAppleRun(ctx, rt, evidence, e.record, false, e.services)
	if err := errors.Join(sampleErr, closeErr, openErr, cleanupErr); err != nil {
		return err
	}
	var err error
	outcome := "launch_failed"
	if r.WorkloadStarted {
		outcome = "exited"
		if runErr != nil {
			outcome = "runtime_failed"
		}
		e.record, err = e.store.RecordObserverAfterWorkload(ctx, r.ID, r.Revision)
		if err != nil {
			return err
		}
		if err = e.sample(ctx, true); err != nil {
			return err
		}
		r = e.record
	}
	if cancelled {
		outcome = "cancelled"
	}
	sealed, err := e.store.SealExecution(ctx, r.ID, r.Revision, outcome)
	if err == nil {
		e.record = sealed
	}
	return err
}

// The same name in another installation or without the exact run label
// cannot establish custody. Confirm absence from a second inventory after rm.
func settleAppleRun(ctx context.Context, rt runtime.Runtime, evidence *networkstate.Evidence, r networkstate.Execution, recovery bool, services *appleServiceScope) (networkstate.Execution, error) {
	id, root, err := rt.AppleIdentity(ctx)
	if err != nil {
		return r, err
	}
	if id != r.DaemonID || root != r.Endpoint {
		return r, errors.New("the Apple Container system changed since the run")
	}
	if len(r.Resources) != 1 || r.Resources[0].Role != "agent" || r.Resources[0].Name == "" {
		return r, errors.New("missing Apple workload identity")
	}
	agent := r.Resources[0]
	if recovery && !r.WorkloadStarted && time.Since(r.StartedAt) < unfinishedCreateSettle {
		return r, errors.New("waiting for an interrupted Apple Container create to settle")
	}
	// With --rm the runtime may be unlinking a stopped VM as the
	// attached CLI returns. A racing rm is neither success nor failure
	// until the same store has confirmed the exact workload is gone.
	var removeErr error
	attempted := false
	for attempt := 0; attempt < 5; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return r, errors.Join(removeErr, ctx.Err())
			case <-time.After(time.Duration(attempt) * 100 * time.Millisecond):
			}
			current, location, err := rt.AppleIdentity(ctx)
			if err != nil || current != id || location != root {
				return r, errors.Join(err, errors.New("the Apple Container system changed during cleanup"))
			}
		}
		rows, err := rt.AppleResources(ctx, "container", true, nil)
		if err != nil {
			return r, err
		}
		found, stopped := false, false
		for _, row := range rows {
			matches := row.Configuration.Labels[appleRunLabel] == r.ID
			if matches != (row.ID == agent.Name) {
				return r, errors.New("the Apple Container name and run label disagree")
			}
			if matches {
				found, stopped = true, row.Status.State == "stopped"
			}
		}
		if !found {
			if services != nil {
				if err := services.cleanup(); err != nil {
					return r, err
				}
			} else if r.AppleLaunch != "" {
				if err := removeAppleStack(ctx, rt, r.AppleProject, r.AppleLaunch); err != nil {
					return r, err
				}
			}
			if evidence == nil {
				return r, nil
			}
			return evidence.ConfirmResourceGone(ctx, r.ID, r.Revision, id, "agent", agent.Name)
		}
		// Give --rm a chance to finish before queueing another mutation.
		if attempted || attempt == 0 && stopped && !recovery {
			continue
		}
		attempted = true
		remove, cancel := context.WithTimeout(ctx, 2*time.Minute)
		code, err := rt.RunInterruptible(remove, nil, nil, nil, "rm", "-f", agent.Name)
		cancel()
		if err != nil || code != 0 {
			removeErr = errors.Join(fmt.Errorf("remove network workload (exit %d)", code), err)
		}
	}
	return r, errors.Join(removeErr, errors.New("network workload still present"))
}

func recoverAppleRun(ctx context.Context, evidence *networkstate.Evidence, r networkstate.Execution, out *NetworkRecovery) networkstate.Execution {
	rt, err := runtime.DetectContext(ctx, "container")
	if err == nil {
		r, err = settleAppleRun(ctx, rt, evidence, r, true, nil)
	}
	if err != nil {
		out.Skipped = err.Error()
	}
	return r
}
