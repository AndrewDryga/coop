package networkstate

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/networkview"
)

// finishedRun seals a run whose custody confirmed every resource and the artifact gone: the only
// kind of record retention may remove.
func finishedRun(t *testing.T, s *Store, record Execution) Execution {
	t.Helper()
	sealed, err := s.mutateExecution(context.Background(), record.ID, record.Revision, func(r *Execution) (bool, error) {
		for i := range r.Resources {
			r.Resources[i].State = "gone"
		}
		r.Artifact.State = "gone"
		r.Snapshot.Terminal, r.WorkloadStarted, r.ObserverAfterWorkload = true, true, true
		r.ReadySequence, r.Snapshot.Sequence = 1, 1
		exact := networkview.MetricCoverage{Status: "exact"}
		r.Snapshot.Coverage = networkview.Coverage{ProxyBytes: exact, Connections: exact, UpstreamFailures: exact, KernelPackets: exact,
			GuardDenials: exact, MaintenanceQueries: exact, MaintenanceBytes: exact, SocketInventory: exact, BoundaryAttribution: exact}
		setSmokeObservationFixture(&r.Snapshot)
		return sealExecution(r, "exited", false)
	})
	if err != nil {
		t.Fatal(err)
	}
	return sealed
}

// sealedWithCleanupOwed seals a run whose resources were never confirmed gone.
func sealedWithCleanupOwed(t *testing.T, s *Store, record Execution) Execution {
	t.Helper()
	snapshot := record.Snapshot
	snapshot.Sequence, snapshot.Terminal = 1, true
	record, err := s.AcceptSnapshot(context.Background(), record.ID, record.Revision, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if record, err = s.SealExecution(context.Background(), record.ID, record.Revision, "exited"); err != nil {
		t.Fatal(err)
	}
	return record
}

func anotherRun(t *testing.T, s *Store, like Execution) Execution {
	t.Helper()
	return runUnder(t, s, like, like.Project, like.Snapshot.PolicyFingerprint)
}

// runUnder starts another setup check's run like the given one, under one project's snapshot.
func runUnder(t *testing.T, s *Store, like Execution, project, fingerprint string) Execution {
	t.Helper()
	record, err := executionSmoke(t, s).CreateExecution(context.Background(), ExecutionSpec{Project: project,
		PolicyFingerprint: fingerprint, Runtime: like.Runtime, DaemonID: like.DaemonID,
		Endpoint: like.Endpoint, GatewayImage: like.GatewayImage, ClientImage: like.ClientImage})
	if err != nil {
		t.Fatal(err)
	}
	return record
}

func TestRetentionRemovesOnlyFinishedRunsPastNinetyDays(t *testing.T) {
	if ExecutionRetention != 90*24*time.Hour {
		t.Fatalf("ExecutionRetention = %v; docs/networking.md promises 90 days", ExecutionRetention)
	}
	s, live := executionFixture(t)
	finished := finishedRun(t, s, anotherRun(t, s, live))
	owed := sealedWithCleanupOwed(t, s, anotherRun(t, s, live))
	evidence, err := OpenEvidence(s.Path(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer evidence.Close()
	ctx := context.Background()
	exists := func(id string) bool {
		_, err := os.Lstat(filepath.Join(s.Path(), "execution-"+id+".json"))
		return err == nil
	}

	// Within the window nothing goes, finished or not: a day short of 90 days after it ended.
	soon := time.Now().Add(ExecutionRetention - 24*time.Hour)
	for _, id := range []string{live.ID, finished.ID, owed.ID} {
		if removed, err := evidence.RemoveExpired(ctx, id, soon); removed || err != nil || !exists(id) {
			t.Fatalf("a run inside the retention window was removed: %s %v %v", id, removed, err)
		}
	}

	later := time.Now().Add(ExecutionRetention + time.Hour)
	page, err := evidence.ExecutionInventory()
	if err != nil || page.Incomplete || len(page.Executions) != 3 {
		t.Fatalf("listing = %+v, %v", page, err)
	}
	for _, summary := range page.Executions {
		if summary.Expired(later) != (summary.ID == finished.ID) {
			t.Errorf("Expired(%s) = %v; only the finished run with nothing owed may expire", summary.ID, summary.Expired(later))
		}
		if removed, err := evidence.RemoveExpired(ctx, summary.ID, later); err != nil || removed != (summary.ID == finished.ID) {
			t.Errorf("RemoveExpired(%s) = %v, %v", summary.ID, removed, err)
		}
	}
	if exists(finished.ID) || !exists(live.ID) || !exists(owed.ID) {
		t.Fatalf("after retention: finished %v, live %v, owed cleanup %v; want only the finished run gone",
			exists(finished.ID), exists(live.ID), exists(owed.ID))
	}
	// Removing it again, as a second settle pass would, is not an error.
	if removed, err := evidence.RemoveExpired(ctx, finished.ID, later); removed || err != nil {
		t.Fatalf("second removal = %v, %v", removed, err)
	}
	if page, err := evidence.ExecutionInventory(); err != nil || page.Incomplete || len(page.Executions) != 2 {
		t.Fatalf("listing after retention = %+v, %v", page, err)
	}
}

// A session's evidence and sealed receipt are built from its runs, and session rows are never
// deleted, so a finished session run is kept past the window a session-less run expires in.
func TestRetentionKeepsASessionsRunsForAsLongAsTheSession(t *testing.T) {
	s, live := executionFixture(t)
	ref := JobSnapshotRef{JobDigest: strings.Repeat("a", 64), SessionID: "remote_one"}
	job, err := s.CaptureJob(ref, nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	record, err := executionSmoke(t, s).CreateExecution(context.Background(), ExecutionSpec{Project: live.Project,
		PolicyFingerprint: job.Fingerprint, JobDigest: ref.JobDigest, SessionID: ref.SessionID, Runtime: live.Runtime,
		DaemonID: live.DaemonID, Endpoint: live.Endpoint, GatewayImage: live.GatewayImage, ClientImage: live.ClientImage})
	if err != nil {
		t.Fatal(err)
	}
	finished := finishedRun(t, s, record)
	evidence, err := OpenEvidence(s.Path(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer evidence.Close()
	later := time.Now().Add(10 * ExecutionRetention)
	page, err := evidence.ExecutionInventory()
	if err != nil || page.Incomplete {
		t.Fatalf("listing = %+v, %v", page, err)
	}
	for _, summary := range page.Executions {
		if summary.ID == finished.ID && (summary.SessionID != ref.SessionID || summary.Expired(later)) {
			t.Fatalf("a finished session run expired: %+v", summary)
		}
	}
	if removed, err := evidence.RemoveExpired(context.Background(), finished.ID, later); removed || err != nil {
		t.Fatalf("RemoveExpired(session run) = %v, %v", removed, err)
	}
	if _, err := os.Lstat(filepath.Join(s.Path(), "execution-"+finished.ID+".json")); err != nil {
		t.Fatal("the session run's record is gone", err)
	}
}

// editorRun starts a `coop acp` editor session's run: the project's own snapshot, and the session id
// of the supervisor that started the box.
func editorRun(t *testing.T, s *Store, like Execution, session string) Execution {
	t.Helper()
	record, err := executionSmoke(t, s).CreateExecution(context.Background(), ExecutionSpec{Project: like.Project,
		PolicyFingerprint: like.Snapshot.PolicyFingerprint, SessionID: session, AttemptID: "acp-" + strings.Repeat("e", 16),
		Runtime: like.Runtime, DaemonID: like.DaemonID, Endpoint: like.Endpoint, GatewayImage: like.GatewayImage, ClientImage: like.ClientImage})
	if err != nil {
		t.Fatal(err)
	}
	return record
}

// An editor session has no session row, so its runs expire by the ordinary rule, all together: one
// run still going keeps every run of its session, and so does a listing not read whole.
func TestRetentionExpiresAnEndedEditorSessionsRunsTogether(t *testing.T) {
	s, live := executionFixture(t)
	const ended, running = "acp-0123456789abcdef", "acp-fedcba9876543210"
	first := finishedRun(t, s, editorRun(t, s, live, ended))
	second := finishedRun(t, s, editorRun(t, s, live, ended))
	runningOld := finishedRun(t, s, editorRun(t, s, live, running))
	editorRun(t, s, live, running) // its box still runs
	// Not an editor session's id: a session service owns it.
	foreign := finishedRun(t, s, editorRun(t, s, live, "acp-not-a-supervisor"))
	ordinary := finishedRun(t, s, anotherRun(t, s, live))
	evidence, err := OpenEvidence(s.Path(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer evidence.Close()
	page, err := evidence.ExecutionInventory()
	if err != nil || page.Incomplete {
		t.Fatalf("listing = %+v, %v", page, err)
	}
	if got := page.Expired(time.Now().Add(ExecutionRetention - time.Hour)); len(got) != 0 {
		t.Fatalf("inside the window Expired = %v", got)
	}
	later := time.Now().Add(ExecutionRetention + time.Hour)
	incomplete := page
	incomplete.Incomplete = true
	if got := incomplete.Expired(later); !slices.Equal(got, []string{ordinary.ID}) {
		t.Fatalf("Expired from a listing not read whole = %v; want only the ordinary run %s", got, ordinary.ID)
	}
	want := []string{first.ID, second.ID, ordinary.ID}
	slices.Sort(want)
	got := page.Expired(later)
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("Expired = %v, want the ended editor session's runs and the ordinary run %v", got, want)
	}
	for _, id := range got {
		if removed, err := evidence.RemoveExpired(context.Background(), id, later); !removed || err != nil {
			t.Fatalf("RemoveExpired(%s) = %v, %v", id, removed, err)
		}
	}
	if removed, err := evidence.RemoveExpired(context.Background(), foreign.ID, later); removed || err != nil {
		t.Fatalf("RemoveExpired(%s of %q) = %v, %v", foreign.ID, foreign.SessionID, removed, err)
	}
	if page, err := evidence.ExecutionInventory(); err != nil || len(page.Executions) != 4 {
		t.Fatalf("after retention %+v, %v; want the live run, the running session's two runs and the foreign one (%s kept)",
			page.Executions, err, runningOld.ID)
	}
}

func TestRetentionKeepsARecordItCannotReadOrThatIsALink(t *testing.T) {
	s, live := executionFixture(t)
	finished := finishedRun(t, s, anotherRun(t, s, live))
	later := time.Now().Add(ExecutionRetention + time.Hour)
	ctx := context.Background()
	evidence, err := OpenEvidence(s.Path(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer evidence.Close()

	// A link planted under a run's name is never followed or removed, even to an expired record.
	moved := filepath.Join(t.TempDir(), "elsewhere.json")
	name := filepath.Join(s.Path(), "execution-"+finished.ID+".json")
	if err := os.Rename(name, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(moved, name); err != nil {
		t.Fatal(err)
	}
	if removed, _ := evidence.RemoveExpired(ctx, finished.ID, later); removed {
		t.Fatal("retention removed a link")
	}
	if _, err := os.Lstat(name); err != nil {
		t.Fatal("the planted link is gone", err)
	}
	if _, err := os.Stat(moved); err != nil {
		t.Fatal("the link's target is gone", err)
	}

	// A record that does not parse stays for a person to look at.
	if err := os.Remove(name); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if removed, _ := evidence.RemoveExpired(ctx, finished.ID, later); removed {
		t.Fatal("retention removed a record it could not read")
	}
	if _, err := os.Lstat(name); err != nil {
		t.Fatal("the unreadable record is gone", err)
	}
}
