package box

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/networkgateway"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/runtime"
)

func (f *filteredExecution) resource(role string) networkstate.Resource {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, resource := range f.record.Resources {
		if resource.Role == role {
			return resource
		}
	}
	return networkstate.Resource{}
}

// Cleanup starts only after host generators and the observation goroutine have
// stopped. Each operation has its own deadline so one wedged resource cannot
// prevent containment attempts on the others.
func (f *filteredExecution) cleanup(workload string) (bool, error) {
	var retire func() error
	if f.filesystem != nil {
		retire = f.filesystem.close
	}
	return f.cleanupWithFilesystem(workload, retire)
}

func (f *filteredExecution) cleanupWithFilesystem(workload string, retire func() error) (agentGone bool, result error) {
	if f.releasePublish != nil {
		defer f.releasePublish() // after the controller, which holds the host ports, is gone
	}
	if closeFilesystem := retire; closeFilesystem != nil {
		retire = func() error { return keptFileProtection(closeFilesystem()) }
	}
	filesystemClosed := false
	defer func() {
		if retire != nil && !filesystemClosed {
			result = errors.Join(result, retire())
		}
	}()
	if f.preparedServices != nil && f.preparedServices.cleanup != nil {
		defer f.preparedServices.cleanup()
	}
	var evidence *networkstate.Evidence
	// contained is what THIS containment pass proved absent at the runtime, for
	// the exits where host storage can no longer record it.
	contained := map[string]bool{}
	defer func() {
		if !agentGone {
			// Lost host storage must not prevent containment of a surviving
			// daemon workload. These stops cannot claim completed custody.
			for _, role := range []string{"agent", "guard", "controller"} {
				ctx, cancel := context.WithTimeout(context.Background(), filteredControlTimeout)
				ref := f.ref(role)
				value, present, err := f.docker.InspectContainer(ctx, ref)
				if err == nil && present {
					ref.ID = value.ID
					err = f.docker.RemoveContainer(ctx, ref)
					if err == nil {
						f.confirmGone(evidence, role, ref)
					}
				}
				// An unfinished create's container may still appear and hold the volumes.
				contained[role] = err == nil && (present || !f.createUnfinished(role))
				result = errors.Join(result, err)
				cancel()
			}
		}
		// The two named volumes are exact-owned custody too. An exit that returned
		// before the ordered walk — lost evidence, an unreadable registry — must
		// still attempt them, or every interrupted run leaks a pair.
		result = errors.Join(result, f.containVolumes(evidence, contained))
		if evidence != nil {
			result = errors.Join(result, evidence.Close())
		}
		// Once the controller has left the uses: networks, and while the Docker it removes this
		// checkout's empty own-serve networks through is still bound.
		f.uses.release()
		result = errors.Join(result, f.docker.Close())
	}()
	if f.record.ID == "" {
		return true, nil
	}
	evidence, err := networkstate.OpenEvidence(f.store.Path(), nil)
	if err != nil {
		return false, err
	}
	// Refresh even after a failed initial publication. A failed read never
	// authorizes abandoning resources whose runtime outcome might be unknown.
	if current, err := f.store.Execution(f.record.ID); err != nil {
		return false, err
	} else {
		f.record = current
	}
	result = errors.Join(result, f.removeResource(evidence, "agent"))
	agentGone = f.resource("agent").State == "gone"
	retainEvidence := false
	finishNetwork := func() error {
		var networkErr error
		guard, guardRan, resolveErr := f.resolveContainer("guard")
		networkErr = errors.Join(networkErr, resolveErr)
		// A guard that was only created never ran: there is nothing to stop and no final observation to
		// take — asking the daemon for one reports a missing file, a failure that never happened.
		if resolveErr == nil && guard.ID != "" && guardRan {
			if agentGone {
				ctx, cancel := context.WithTimeout(context.Background(), filteredControlTimeout)
				// This round-trip happens after exact agent absence. A guard that
				// already terminated cannot produce the causal liveness reply.
				if _, err := f.docker.ExecRead(ctx, guard, 4096, "/usr/local/bin/coop-net", "live"); err == nil {
					networkErr = errors.Join(networkErr, f.update(func(r networkstate.Execution) (networkstate.Execution, error) {
						return f.store.RecordObserverAfterWorkload(ctx, r.ID, r.Revision)
					}))
				}
				cancel()
			}
			ctx, cancel := context.WithTimeout(context.Background(), filteredControlTimeout)
			stopErr := f.docker.StopContainer(ctx, guard, 10)
			cancel()
			networkErr = errors.Join(networkErr, stopErr)
			if stopErr == nil && agentGone {
				// Terminal collector evidence is not workload-wide coverage when an
				// agent might still survive. Never accept that misleading final frame.
				ctx, cancel := context.WithTimeout(context.Background(), filteredControlTimeout)
				data, captureErr := f.docker.CopyArchive(ctx, guard, networkgateway.FinalObservationPath, networkgateway.MaxSnapshotBytes+64<<10)
				if errors.Is(captureErr, context.DeadlineExceeded) {
					captureErr = errFinalRecordSlow
				}
				if captureErr == nil {
					var observation []byte
					observation, captureErr = finalObservationFile(data)
					if captureErr == nil {
						snapshot, decodeErr := f.readObservation(observation)
						if decodeErr != nil || !snapshot.Terminal {
							captureErr = errors.New("terminal network observation is invalid")
						} else if persistErr := f.accept(ctx, snapshot); persistErr != nil {
							// Do not destroy the last source after ambiguous persistence.
							retainEvidence, captureErr = true, persistErr
						}
					}
				}
				cancel()
				// Missing/corrupt final evidence becomes a partial receipt. It must
				// not prevent stopping the workload or exact-owned resource cleanup.
				networkErr = errors.Join(networkErr, captureErr)
			}
		}
		// Removing the guard and stopping the controller are independent — the guard has stopped and its
		// final observation is taken — so they run together; only the controller's removal needs the
		// guard gone.
		var guardErr, controllerErr error
		var steps sync.WaitGroup
		if !retainEvidence {
			steps.Go(func() { guardErr = f.removeResource(evidence, "guard") })
		}
		steps.Go(func() {
			controller, _, err := f.resolveContainer("controller")
			if err != nil || controller.ID == "" {
				controllerErr = err
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), filteredControlTimeout)
			controllerErr = f.docker.StopContainer(ctx, controller, 0)
			cancel()
		})
		steps.Wait()
		networkErr = errors.Join(networkErr, guardErr, controllerErr)
		if !retainEvidence && f.resource("guard").State == "gone" && agentGone {
			networkErr = errors.Join(networkErr, f.removeResource(evidence, "controller"))
		}
		consumersGone := agentGone && f.resource("guard").State == "gone" && f.resource("controller").State == "gone"
		if consumersGone {
			// With every consumer gone the two volumes are independent too.
			var ipcErr, observationsErr error
			var volumes sync.WaitGroup
			volumes.Go(func() { ipcErr = f.removeResource(evidence, "ipc") })
			volumes.Go(func() { observationsErr = f.removeResource(evidence, "observations") })
			volumes.Wait()
			networkErr = errors.Join(networkErr, ipcErr, observationsErr)
			ctx, cancel := context.WithTimeout(context.Background(), filteredControlTimeout)
			networkErr = errors.Join(networkErr, f.update(func(r networkstate.Execution) (networkstate.Execution, error) {
				return evidence.CleanupArtifacts(ctx, r.ID, r.Revision)
			}))
			cancel()
		}
		return networkErr
	}
	// Remove the shared consumer once before overlapping independent retirement.
	// If absence is uncertain, preserve sequential containment and its custody.
	if retire != nil && agentGone {
		filesystemClosed = true
		result = errors.Join(result, together(context.Background(), finishNetwork, retire))
	} else {
		result = errors.Join(result, finishNetwork())
		if retire != nil {
			filesystemClosed = true
			result = errors.Join(result, retire())
		}
	}
	if !retainEvidence {
		ctx, cancel := context.WithTimeout(context.Background(), filteredControlTimeout)
		result = errors.Join(result, f.update(func(r networkstate.Execution) (networkstate.Execution, error) {
			return f.store.SealExecution(ctx, r.ID, r.Revision, workload)
		}))
		cancel()
	}
	return agentGone, result
}

// containVolumes removes this run's named volumes once nothing can still be
// using them. A container whose absence is unproven keeps them: a volume under a
// live consumer is not cleanup, and the receipt says pending rather than lying.
func (f *filteredExecution) containVolumes(evidence *networkstate.Evidence, contained map[string]bool) error {
	if f.record.ID == "" {
		return nil
	}
	for _, role := range []string{"agent", "guard", "controller"} {
		if f.resource(role).State != "gone" && !contained[role] {
			return nil
		}
	}
	var result error
	for _, role := range []string{"ipc", "observations"} {
		if f.resource(role).State == "gone" {
			continue
		}
		if evidence != nil {
			result = errors.Join(result, f.removeResource(evidence, role))
			continue
		}
		// Without an evidence handle the runtime object is still contained; the
		// record cannot be updated, so the receipt stays honestly pending.
		ctx, cancel := context.WithTimeout(context.Background(), filteredControlTimeout)
		ref := f.ref(role)
		if _, present, err := f.docker.InspectVolume(ctx, ref); err != nil {
			result = errors.Join(result, err)
		} else if present {
			result = errors.Join(result, f.docker.RemoveVolume(ctx, ref))
		}
		cancel()
	}
	return result
}

// confirmGone records a containment removal when host storage still answers. It
// is best effort by design: the runtime object is already gone, and a failed
// note must not turn successful containment into an error nobody can act on.
func (f *filteredExecution) confirmGone(evidence *networkstate.Evidence, role string, ref runtime.DockerRef) {
	if evidence == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), filteredControlTimeout)
	defer cancel()
	_ = f.update(func(r networkstate.Execution) (networkstate.Execution, error) {
		return evidence.ConfirmResourceGone(ctx, r.ID, r.Revision, r.DaemonID, role, ref.Name)
	})
}

// errFinalRecordSlow is what a person reads when Docker did not hand over a run's final network record
// in time. By then the agent's box has stopped and the run's work is on the host, so it says what the
// record lost and what to do about it, not Docker's own "context deadline exceeded".
//
//lint:ignore ST1005 it is a sentence for a person, and Docker is a name
var errFinalRecordSlow = errors.New("Docker was too slow to hand over this run's final network record, so the record is incomplete. The box has stopped and your work is kept. Run it again when Docker is less busy if you need the full record")

func finalObservationFile(data []byte) ([]byte, error) {
	reader := tar.NewReader(bytes.NewReader(data))
	header, err := reader.Next()
	if err != nil || header.Name != "final.json" || header.Typeflag != tar.TypeReg || header.Size < 1 || header.Size > networkgateway.MaxSnapshotBytes || header.Linkname != "" {
		return nil, errors.New("terminal network archive is invalid")
	}
	value, err := io.ReadAll(io.LimitReader(reader, networkgateway.MaxSnapshotBytes+1))
	if err != nil || int64(len(value)) != header.Size {
		return nil, errors.New("terminal network archive is incomplete")
	}
	if _, err := reader.Next(); err != io.EOF {
		return nil, errors.New("terminal network archive contains unexpected entries")
	}
	return value, nil
}

// resolveContainer is role's container as the runtime has it: the ID this supervisor's create
// returned, or else the container under the run's fixed name and labels, and whether it ever ran.
// An absent one has no ID.
func (f *filteredExecution) resolveContainer(role string) (runtime.DockerRef, bool, error) {
	ref := f.ref(role)
	ctx, cancel := context.WithTimeout(context.Background(), filteredControlTimeout)
	defer cancel()
	value, present, err := f.docker.InspectContainer(ctx, ref)
	if err != nil || !present {
		ref.ID = ""
		return ref, false, err
	}
	ref.ID = value.ID
	f.mu.Lock()
	f.ids[role] = value.ID
	f.mu.Unlock()
	return ref, !value.State.StartedAt.IsZero(), nil
}

func (f *filteredExecution) removeResource(evidence *networkstate.Evidence, role string) error {
	resource := f.resource(role)
	if resource.State == "gone" {
		return nil
	}
	ref := f.ref(role)
	if resource.Kind == "container" {
		var err error
		if ref, _, err = f.resolveContainer(role); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), filteredControlTimeout)
	defer cancel()
	switch {
	case resource.Kind != "container":
		if f.createUnfinished(role) {
			if _, present, err := f.docker.InspectVolume(ctx, ref); err != nil {
				return err
			} else if !present {
				return unfinishedCreateError(role, resource.Kind)
			}
		}
		if err := f.docker.RemoveVolume(ctx, ref); err != nil {
			return err
		}
	case ref.ID == "" && f.createUnfinished(role):
		return unfinishedCreateError(role, resource.Kind)
	case ref.ID != "":
		// Force removal remains available after a failed graceful stop.
		stopCtx, stop := context.WithTimeout(context.Background(), filteredControlTimeout)
		grace := 0
		if role == "agent" {
			grace = 10 // give provider transcripts the same bounded drain as the guard
		}
		_ = f.docker.StopContainer(stopCtx, ref, grace)
		stop()
		cancel()
		ctx, cancel = context.WithTimeout(context.Background(), filteredControlTimeout)
		defer cancel()
		if err := f.docker.RemoveContainer(ctx, ref); err != nil {
			return err
		}
	}
	return f.update(func(r networkstate.Execution) (networkstate.Execution, error) {
		return evidence.ConfirmResourceGone(ctx, r.ID, r.Revision, r.DaemonID, role, ref.Name)
	})
}

// unfinishedCreateError is cleanup not finding a resource whose create Coop stopped waiting for.
// Docker can still finish that create, so the record keeps the resource open, its volumes stay
// with it, and recovery removes whatever Docker made once this process has exited: before a later
// filtered run starts, or when the person runs coop net recover.
func unfinishedCreateError(role, kind string) error {
	return fmt.Errorf("docker was still creating this run's %s %s when Coop stopped waiting, so Coop cannot confirm it is gone. A later filtered run removes it first, or run coop net recover", role, kind)
}

// teardown is the filtered launch's own ending, lifted out of Run so it has ONE implementation.
// This process owns the box, its gateway, its volumes and its receipt and none of it is --rm, so
// every path that starts a filtered launch has to finish it exactly this way — which is precisely
// why it must not be copied into a second launcher that would then drift from it.
//
// It takes the caller's final exit code, error and stop reason, and returns the error to report plus
// the teardown error the caller records; everything else it needs it already owns.
func (f *filteredExecution) teardown(spec RunSpec, sections *launchSections, execution forkspace.ExecutionRecord,
	exitCode int, result error, stopped string) (reported error, teardownErr error) {
	workload := f.workloadOutcome(exitCode, result, spec.Ctx.Err() != nil)
	gone, cleanupErr := f.cleanup(workload)
	if execution.ID != "" && gone {
		cleanupErr = errors.Join(cleanupErr, forkspace.EndExecution(spec.ActivityRepo, execution))
	}
	result, teardownErr = errors.Join(result, cleanupErr), cleanupErr
	// After sealing, so the summary reports the receipt's own
	// evidence rather than a snapshot cleanup was still amending.
	// The hook fires in every mode — the loop and every quiet
	// embedding surface the same facts in their own output — while
	// the full run projection belongs to an interactive box that
	// reached its main process: before that there is no traffic to
	// report, and the failure is the whole story.
	report := f.report()
	if report.RunID != "" && spec.OnNetworkReport != nil {
		spec.OnNetworkReport(report)
	}
	if sections.interactive && f.started() {
		// Only a confirmed removal earns the completed sentence; a cleanup that
		// could not finish leaves the box's fate to the error it just returned.
		if gone && cleanupErr == nil {
			sections.stopped(stopped)
		}
		f.printRun()
	}

	return result, teardownErr
}
