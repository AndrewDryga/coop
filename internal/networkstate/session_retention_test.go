package networkstate

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// sessionRun starts one run under a controller job's snapshot, capturing it first.
func sessionRun(t *testing.T, s *Store, like Execution, ref JobSnapshotRef) (Execution, string) {
	t.Helper()
	job, err := s.CaptureJob(ref, nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	record, err := executionSmoke(t, s).CreateExecution(context.Background(), ExecutionSpec{Project: like.Project,
		PolicyFingerprint: job.Fingerprint, JobDigest: ref.JobDigest, SessionID: ref.SessionID, Runtime: like.Runtime,
		DaemonID: like.DaemonID, Endpoint: like.Endpoint, GatewayImage: like.GatewayImage, ClientImage: like.ClientImage})
	if err != nil {
		t.Fatal(err)
	}
	return record, job.Fingerprint
}

func storeHas(t *testing.T, s *Store, name string) bool {
	t.Helper()
	_, err := os.Lstat(filepath.Join(s.Path(), name))
	return err == nil
}

// A closed session's runs and job snapshot expire by the rule an ordinary run follows, all
// together; a session whose runs are not all settled, and another session that reuses the id
// under another job, keep everything.
func TestClosedSessionRecordsExpireTogetherByExactIdentity(t *testing.T) {
	s, live := executionFixture(t)
	closedRef := JobSnapshotRef{JobDigest: strings.Repeat("a", 64), SessionID: "remote_closed"}
	first, closedPolicy := sessionRun(t, s, live, closedRef)
	first = finishedRun(t, s, first)
	second, _ := sessionRun(t, s, live, closedRef)
	second = finishedRun(t, s, second)
	// Another workspace's session with the same id ran under another job: another scope.
	twinRef := JobSnapshotRef{JobDigest: strings.Repeat("b", 64), SessionID: closedRef.SessionID}
	twin, twinPolicy := sessionRun(t, s, live, twinRef)
	twin = finishedRun(t, s, twin)
	// A closed session one of whose runs still owes cleanup.
	owedRef := JobSnapshotRef{JobDigest: strings.Repeat("c", 64), SessionID: "remote_owed"}
	settled, owedPolicy := sessionRun(t, s, live, owedRef)
	settled = finishedRun(t, s, settled)
	owed, _ := sessionRun(t, s, live, owedRef)
	owed = sealedWithCleanupOwed(t, s, owed)

	evidence, err := OpenEvidence(s.Path(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer evidence.Close()
	ctx := context.Background()
	closed := []ClosedSession{{Job: closedRef, Fingerprint: closedPolicy}, {Job: owedRef, Fingerprint: owedPolicy}}
	all := []string{"execution-" + first.ID + ".json", "execution-" + second.ID + ".json", snapshotRecord(closedPolicy),
		"execution-" + twin.ID + ".json", snapshotRecord(twinPolicy),
		"execution-" + settled.ID + ".json", "execution-" + owed.ID + ".json", snapshotRecord(owedPolicy)}

	// A day short of 90 days after the runs ended nothing goes.
	if removed, err := evidence.RemoveClosedSessions(ctx, closed, time.Now().Add(ExecutionRetention-24*time.Hour)); removed != 0 || err != nil {
		t.Fatalf("inside the window = %d, %v", removed, err)
	}
	for _, name := range all {
		if !storeHas(t, s, name) {
			t.Fatalf("%s was removed inside the retention window", name)
		}
	}

	later := time.Now().Add(ExecutionRetention + time.Hour)
	if removed, err := evidence.RemoveClosedSessions(ctx, closed, later); removed != 1 || err != nil {
		t.Fatalf("past the window = %d, %v; want the one settled session", removed, err)
	}
	for i, name := range all {
		if gone := !storeHas(t, s, name); gone != (i < 3) {
			t.Errorf("%s gone = %v; only the settled closed session's records may go", name, gone)
		}
	}
	// A second pass finds the session done, and is no error.
	if removed, err := evidence.RemoveClosedSessions(ctx, closed, later); removed != 0 || err != nil {
		t.Fatalf("second pass = %d, %v", removed, err)
	}
	// Ordinary retention still keeps every session's run.
	if removed, err := evidence.RemoveExpired(ctx, twin.ID, later); removed || err != nil {
		t.Fatalf("RemoveExpired(another session's run) = %v, %v", removed, err)
	}
}

// A record that cannot be read may be the closed session's unsettled run, so it holds every removal.
func TestClosedSessionRecordsStayWhileARecordCannotBeRead(t *testing.T) {
	s, live := executionFixture(t)
	ref := JobSnapshotRef{JobDigest: strings.Repeat("a", 64), SessionID: "remote_closed"}
	run, policy := sessionRun(t, s, live, ref)
	run = finishedRun(t, s, run)
	unreadable := filepath.Join(s.Path(), "execution-"+strings.Repeat("e", 32)+".json")
	if err := os.WriteFile(unreadable, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	evidence, err := OpenEvidence(s.Path(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer evidence.Close()
	closed := []ClosedSession{{Job: ref, Fingerprint: policy}}
	if removed, err := evidence.RemoveClosedSessions(context.Background(), closed, time.Now().Add(ExecutionRetention+time.Hour)); removed != 0 || err == nil {
		t.Fatalf("with an unreadable record = %d, %v; want nothing removed and the reason", removed, err)
	}
	if !storeHas(t, s, "execution-"+run.ID+".json") || !storeHas(t, s, snapshotRecord(policy)) {
		t.Fatal("a closed session's records went while another record could not be read")
	}
}
