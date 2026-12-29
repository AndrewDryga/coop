//go:build networkruntimee2e

package box

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/runtime"
)

const appleTrialChild = "COOP_TEST_APPLE_NETWORK_CHILD"

type appleTrial struct{ Repo, Dir, Fingerprint string }

// Run a real filtered workload in a disposable supervisor. Only the parent
// controls interruption, after observing both the marker and live VM identity.
func runAppleTrialChild(t *testing.T, raw string) {
	var trial appleTrial
	if err := json.Unmarshal([]byte(raw), &trial); err != nil {
		t.Fatal(err)
	}
	cfg := appleTrialConfig(trial.Dir)
	rt := fixtureRuntime(t, cfg)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	store, err := appleStore(cfg, trial.Repo)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	capture := &CapturedEgress{Store: store, Project: trial.Repo, Fingerprint: trial.Fingerprint, QualificationID: appleQualification + rt.ImageIDContext(ctx, appleBase())}
	done := make(chan error, 1)
	go func() {
		_, err := Run(cfg, rt, RunSpec{Repo: trial.Repo, Workdir: "/workspace", Image: appleBase(), Batch: true, Quiet: true, Ctx: ctx, Stdout: io.Discard, Stderr: os.Stderr, CapturedEgress: capture, Cmd: []string{"sh", "-ec", ": > running; exec sleep 90"}})
		done <- err
	}()
	for {
		select {
		case err := <-done:
			t.Fatalf("workload ended before interruption: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
		if _, err := os.Stat(filepath.Join(trial.Dir, "disconnect")); err == nil {
			break
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "network observation stopped on Apple Container") || ctx.Err() != nil {
			t.Fatalf("unexpected observer loss outcome: %v, context %v", err, ctx.Err())
		}
	case <-time.After(20 * time.Second):
		cancel()
		<-done
		t.Fatal("workload continued after losing its observation store")
	}
}

func checkAppleInterruption(t *testing.T, rt runtime.Runtime, store *networkstate.Store, failure string) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	pins := func() []string {
		t.Helper()
		var out []string
		for _, name := range []string{"coop-apple-init", "coop-apple-run"} {
			tags, err := rt.ImageTags(ctx, name)
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, tags...)
		}
		slices.Sort(out)
		return out
	}
	before := pins()
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mode := egress.Filtered
	policy, err := store.Admit(repo, networkstate.Admission{InvocationMode: &mode})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	raw, err := json.Marshal(appleTrial{repo, dir, policy.Fingerprint})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRestrictedNetworkRuntime$/^enforcement$")
	cmd.Env = append(os.Environ(), appleTrialChild+"="+string(raw))
	cmd.Stderr, cmd.Stdout = os.Stderr, os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait(); close(exited) }()
	defer func() {
		_ = cmd.Process.Kill()
		<-exited
	}()
	for {
		if _, err := os.Stat(filepath.Join(repo, "running")); err == nil {
			break
		}
		select {
		case err := <-exited:
			t.Fatalf("supervisor ended before readiness: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
	evidence, err := networkstate.OpenEvidence(store.Path(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer evidence.Close()
	var run networkstate.Execution
	_, err = evidence.VisitExecutions(nil, func(r networkstate.Execution) {
		if r.Project == repo {
			run = r
		}
	})
	if err != nil || !run.WorkloadStarted || run.Receipt != nil || len(run.Resources) != 1 {
		t.Fatalf("missing active workload: %v", err)
	}
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), time.Minute)
		defer stop()
		if results, err := RecoverNetworkRuns(cleanup, rt, run.ID); err != nil {
			t.Error(err)
		} else {
			for _, r := range results {
				if r.Skipped != "" || len(r.Pending)+len(r.Failures) > 0 {
					t.Errorf("incomplete cleanup: %+v", r)
				}
			}
		}
	})
	inventory := func() []runtime.AppleResource {
		t.Helper()
		rows, err := rt.AppleResources(ctx, "container", true, map[string]string{appleRunLabel: run.ID})
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	if rows := inventory(); len(rows) != 1 || rows[0].ID != run.Resources[0].Name || rows[0].Status.State != "running" {
		t.Fatal("VM identity or state disagrees with the active record")
	}
	if failure == "supervisor-loss" {
		if err := cmd.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		var exit *exec.ExitError
		if err := <-exited; !errors.As(err, &exit) {
			t.Fatalf("expected interrupted supervisor: %v", err)
		}
	} else {
		if err := os.WriteFile(filepath.Join(dir, "disconnect"), nil, 0600); err != nil {
			t.Fatal(err)
		}
		if err := <-exited; err != nil {
			t.Fatalf("observer loss: %v", err)
		}
		if len(inventory()) != 0 {
			t.Fatal("observer failure left its VM running")
		}
	}
	if r, err := store.Execution(run.ID); err != nil || r.Receipt != nil {
		t.Fatalf("expected unsealed execution: %v", err)
	}
	results, err := RecoverNetworkRuns(ctx, rt, "")
	i := slices.IndexFunc(results, func(r NetworkRecovery) bool { return r.RunID == run.ID })
	if err != nil || i < 0 || !results[i].Sealed || results[i].Skipped != "" || len(results[i].Failures)+len(results[i].Pending) > 0 {
		t.Fatalf("recovery: %+v %v", results, err)
	}
	if len(inventory()) != 0 {
		t.Fatal("recovery left a VM behind")
	}
	if after := pins(); !slices.Equal(before, after) {
		t.Fatalf("temporary image tags changed: %v -> %v", before, after)
	}
	r, err := store.Execution(run.ID)
	if err != nil || r.Receipt == nil || r.Resources[0].State != "gone" {
		t.Fatalf("missing settlement: %v", err)
	}
	receipt := r.Receipt
	if receipt.Workload != "supervisor_lost" || receipt.Finality != "final" || receipt.Cleanup != "complete" || receipt.Completeness != "partial" || !receipt.Snapshot.Loss.Unknown || !slices.Contains(receipt.Snapshot.Loss.Reasons, "terminal_observation_unavailable") {
		t.Fatalf("wrong interruption receipt: %+v", receipt)
	}
	if _, err := RecoverNetworkRuns(ctx, rt, run.ID); err != nil {
		t.Fatal(err)
	}
	if again, err := store.Execution(run.ID); err != nil || again.Revision != r.Revision {
		t.Fatalf("repeat recovery changed the receipt: %v", err)
	}
}
