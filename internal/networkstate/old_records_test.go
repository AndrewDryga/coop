package networkstate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/AndrewDryga/coop/internal/egress"
)

// plantOld files a record an older co:op wrote and returns its name.
func plantOld(t *testing.T, s *Store, name string, record any) string {
	t.Helper()
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.Path(), name), data, 0o600); err != nil {
		t.Fatal(err)
	}
	return name
}

func approvedProject(t *testing.T, s *Store) string {
	t.Helper()
	project := t.TempDir()
	if err := approve(s, project, egress.Filtered, []egress.Rule{rule("docs.example.com")}, nil); err != nil {
		t.Fatal(err)
	}
	return project
}

func canonicalOf(t *testing.T, project string) string {
	t.Helper()
	canonical, err := canonicalPath(project)
	if err != nil {
		t.Fatal(err)
	}
	return canonical
}

// wantOldRecords asserts err refuses by name, with the fix, and returns the refusal.
func wantOldRecords(t *testing.T, err error, names ...string) *OldRecordsError {
	t.Helper()
	var refusal *OldRecordsError
	if !errors.As(err, &refusal) {
		t.Fatalf("error = %v; want a refusal that names the old records", err)
	}
	for _, name := range names {
		if !strings.Contains(err.Error(), name) {
			t.Fatalf("refusal %q does not name %s", err, name)
		}
	}
	if !strings.Contains(err.Error(), "coop net forget") && !strings.Contains(err.Error(), "co:op v12.1.0") {
		t.Fatalf("refusal %q names no fix", err)
	}
	return refusal
}

// An approval an older build filed under the keyed id is not read, and its project is refused by
// name through every entry: launch, preview, review and the withdrawal lookup. A project it cannot
// belong to is not.
func TestKeyedApprovalRefusesItsProjectByNameAndNoOther(t *testing.T) {
	s := openStore(t)
	project, other := approvedProject(t, s), approvedProject(t, s)
	legacy := legacyProjectRecords(t, s, project)
	name := approvalRecord(legacy)
	requests := []egress.Rule{rule("docs.example.com")}

	_, err := s.Admit(project, Admission{Requests: requests})
	wantOldRecords(t, err, name, "coop net forget --project "+canonicalOf(t, project))
	_, err = s.admissionPreview(project, Admission{Requests: requests})
	wantOldRecords(t, err, name)
	_, err = s.ReviewApproval(project, egress.Filtered, requests, nil, nil, nil, nil)
	wantOldRecords(t, err, name)
	_, err = s.Withdrawn(project)
	wantOldRecords(t, err, name)
	_, err = PreviewAdmission(s.Path(), project, nil, Admission{Requests: requests})
	wantOldRecords(t, err, name)

	if _, err := s.Admit(other, Admission{Requests: requests}); err != nil {
		t.Fatalf("an unrelated project was refused over another project's old record: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(s.Path(), name)); err != nil {
		t.Fatalf("the refusal changed the old record: %v", err)
	}
}

// A withdrawal is a barrier. An older build's, under the keyed id, must still refuse its project
// (it used to move to the plain id); Forget then files the current barrier and removes the old
// files, so the project stays refused and nothing needs the old reader.
func TestKeyedWithdrawalStillRefusesAndForgetKeepsTheBarrier(t *testing.T) {
	s := openStore(t)
	project := t.TempDir()
	legacy := s.keyedProjectID(canonicalOf(t, project))
	name := plantOld(t, s, withdrawalRecord(legacy), Withdrawal{Version: 1, ProjectID: legacy})
	for _, input := range []Admission{{}, {Requests: []egress.Rule{rule("example.com")}}} {
		_, err := s.Admit(project, input)
		wantOldRecords(t, err, name)
	}
	_, err := s.Withdrawn(project)
	wantOldRecords(t, err, name)

	record, err := s.ApprovalAt(project)
	if err != nil {
		t.Fatal(err)
	}
	if removed, err := s.Forget(context.Background(), record); err != nil || !removed {
		t.Fatalf("Forget = %v, %v", removed, err)
	}
	if _, err := os.Lstat(filepath.Join(s.Path(), name)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the old withdrawal survived Forget: %v", err)
	}
	if withdrawn, err := s.Withdrawn(project); err != nil || !withdrawn {
		t.Fatalf("after Forget withdrawn = %v, %v; the barrier was lost", withdrawn, err)
	}
	_, err = s.Admit(project, Admission{})
	if pending := (*PendingApproval)(nil); !errors.As(err, &pending) || !strings.Contains(pending.Reason, "withdrawn") {
		t.Fatalf("a launch after Forget = %v; want the withdrawal's refusal", err)
	}
}

// Forget takes back an older build's approval with its private anchor and leaves the project
// refused; approving afterwards works.
func TestForgetRemovesAnOlderApprovalAndItsAnchor(t *testing.T) {
	s := openStore(t)
	project := approvedProject(t, s)
	legacy := legacyProjectRecords(t, s, project)
	record, err := s.ApprovalAt(project)
	if err != nil {
		t.Fatal(err)
	}
	if removed, err := s.Forget(context.Background(), record); err != nil || !removed {
		t.Fatalf("Forget = %v, %v", removed, err)
	}
	matches, err := filepath.Glob(filepath.Join(s.Path(), "project-"+legacy+"-*.anchor"))
	if err != nil || len(matches) != 0 {
		t.Fatalf("the old anchor survived: %v, %v", matches, err)
	}
	if _, err := os.Lstat(filepath.Join(s.Path(), approvalRecord(legacy))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the old approval survived: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(project, ProjectApprovalMarker)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the checkout's marker survived the forget: %v", err)
	}
	if pending := pendingAfter(t, s, project, Admission{}); pending == nil {
		t.Fatal("a launch after forgetting was not refused")
	}
	if withdrawn, err := s.Withdrawn(project); err != nil || !withdrawn {
		t.Fatalf("withdrawn after forgetting = %v, %v", withdrawn, err)
	}
	if err := approve(s, project, egress.Filtered, []egress.Rule{rule("docs.example.com")}, nil); err != nil {
		t.Fatalf("approving after the forget: %v", err)
	}
}

// A version 3 approval or version 1 withdrawal under the project's own plain id is refused too,
// and Forget clears it without losing the barrier.
func TestOldVersionUnderThePlainIDIsRefused(t *testing.T) {
	s := openStore(t)
	project := t.TempDir()
	id := s.projectKey(canonicalOf(t, project))
	name := plantOld(t, s, withdrawalRecord(id), Withdrawal{Version: 1, ProjectID: id})
	_, err := s.Admit(project, Admission{})
	wantOldRecords(t, err, name)
	record, err := s.ApprovalAt(project)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Forget(context.Background(), record); err != nil {
		t.Fatal(err)
	}
	if found, err := s.withdrawn(id); err != nil || !found {
		t.Fatalf("withdrawal under the plain id after Forget = %v, %v", found, err)
	}

	approved := approvedProject(t, s)
	aid := s.projectKey(canonicalOf(t, approved))
	approval, err := s.approval(aid)
	if err != nil {
		t.Fatal(err)
	}
	approval.Version = 3
	aname := plantOld(t, s, approvalRecord(aid), approval)
	_, err = s.Admit(approved, Admission{})
	wantOldRecords(t, err, aname)
}

// A run record at version 1 refuses the project it names, by name, and is not read.
func TestExecutionVersionOneRefusesItsProject(t *testing.T) {
	s, record := executionFixture(t)
	path := filepath.Join(s.Path(), "execution-"+record.ID+".json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	raw["version"] = 1
	if data, err = json.Marshal(raw); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Execution(record.ID); err == nil || !strings.Contains(err.Error(), "older co:op") {
		t.Fatalf("Execution of a version 1 record = %v; want a refusal that says so", err)
	}
	mode := egress.Filtered
	_, err = s.Admit(record.Project, Admission{InvocationMode: &mode})
	wantOldRecords(t, err, "execution-"+record.ID+".json")
	if _, err := s.Admit(t.TempDir(), Admission{InvocationMode: &mode}); err != nil {
		t.Fatalf("a project the run does not name was refused: %v", err)
	}
	after, err := os.ReadFile(path)
	if err != nil || string(after) != string(data) {
		t.Fatalf("the refusal changed the run record: %v", err)
	}
}

// Without the owner key nothing proves whose a keyed file is, so any old-format approval or
// withdrawal refuses every project.
func TestOldRecordsWithoutTheKeyRefuseEveryProject(t *testing.T) {
	s := openStore(t)
	stranger := strings.Repeat("ab", 32)
	name := plantOld(t, s, withdrawalRecord(stranger), Withdrawal{Version: 1, ProjectID: stranger})
	project := t.TempDir()
	if found, err := s.oldRecordsFor(canonicalOf(t, project)); err != nil || found != nil {
		t.Fatalf("with the key, another project's old record refused this one: %v, %v", found, err)
	}
	key := s.key
	s.key = nil
	t.Cleanup(func() { s.key = key })
	found, err := s.oldRecordsFor(canonicalOf(t, project))
	if err != nil || found == nil || len(found.Files) != 1 || found.Files[0] != name {
		t.Fatalf("without the key = %+v, %v; want the old withdrawal named", found, err)
	}
}

// A run record an older Linux build wrote names its supervisor in a token shape this Coop no longer
// reads: reading it gives a named refusal with the fixes, and the record is left as it is.
func TestExecutionWithAnOldLinuxSupervisorTokenIsRefusedByName(t *testing.T) {
	s, record := executionFixture(t)
	path := filepath.Join(s.Path(), "execution-"+record.ID+".json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var stored Execution
	if err := json.Unmarshal(data, &stored); err != nil {
		t.Fatal(err)
	}
	stored.Supervisor.StartToken = "linux-proc-v1:boot:123"
	if data, err = json.Marshal(stored); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Execution(record.ID); err == nil || !strings.Contains(err.Error(), "Linux format") ||
		!strings.Contains(err.Error(), "v12.1.0") {
		t.Fatalf("Execution = %v; want a refusal naming the old Linux format and the converting build", err)
	}
	if after, err := os.ReadFile(path); err != nil || string(after) != string(data) {
		t.Fatalf("the refusal changed the run record: %v", err)
	}
}

// readsOf counts the records a Store reads. Heads are read several at a time, so it locks.
func readsOf(s *Store) func() map[string]int {
	var mu sync.Mutex
	reads := map[string]int{}
	s.onRead = func(name string) {
		mu.Lock()
		reads[name]++
		mu.Unlock()
	}
	return func() map[string]int {
		mu.Lock()
		defer mu.Unlock()
		return maps.Clone(reads)
	}
}

// forgetRecordHeads empties the heads this process keeps, as a new process starts.
func forgetRecordHeads(t *testing.T) {
	t.Helper()
	recordHeads.Lock()
	recordHeads.m = nil
	recordHeads.Unlock()
}

// One command looks its project up several times, through several Stores; the old-record scan behind
// each lookup checks every run record, so it reads each one once per process, not once per lookup.
func TestOldRecordScanReadsEachRunOncePerProcess(t *testing.T) {
	setup, record := executionFixture(t)
	forgetRecordHeads(t)
	name := "execution-" + record.ID + ".json"
	mode := egress.Filtered
	input := Admission{InvocationMode: &mode}
	total := 0
	var s *Store
	for range 2 {
		var err error
		s, err = Open(setup.Path(), nil) // a fresh Store, as each lookup of a command opens one
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		reads := readsOf(s)
		if _, err := s.admissionPreview(record.Project, input); err != nil {
			t.Fatal(err)
		}
		snapshot, err := s.Admit(record.Project, input)
		if err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if _, err := s.LoadSnapshot(record.Project, snapshot.Fingerprint); err != nil {
				t.Fatal(err)
			}
		}
		total += reads()[name]
	}
	if total != 1 {
		t.Fatalf("the run record was read %d times across one process's lookups; want once", total)
	}

	// A record an older co:op rewrites afterwards is read again and refuses the project.
	path := filepath.Join(s.Path(), name)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	raw["version"] = 1
	if data, err = json.Marshal(raw); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = s.Admit(record.Project, input)
	wantOldRecords(t, err, name)
}

// runWithTail files a run record of project at version, in coop's own field order, whose rest is
// tail bytes of no valid JSON.
func runWithTail(t *testing.T, s *Store, project string, version, tail int) string {
	t.Helper()
	name := fmt.Sprintf("execution-%032x.json", version)
	where, err := json.Marshal(project)
	if err != nil {
		t.Fatal(err)
	}
	data := fmt.Sprintf(`{"version":%d,"revision":"1","project":%s,"resources":%s`, version, where, strings.Repeat("[", tail))
	if err := os.WriteFile(filepath.Join(s.Path(), name), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	return name
}

// The old-record scan reads only what it needs: of the store, the run records and the approvals and
// withdrawals that could be this project's; of a run record, its head. A run's resources and
// snapshot, most of a store's bytes, are never parsed, so a broken rest neither refuses a project
// over a current run nor hides an old one.
func TestOldRecordScanReadsOnlyTheHeadsItNeeds(t *testing.T) {
	s := openStore(t)
	project := approvedProject(t, s)
	canonical := canonicalOf(t, project)
	forgetRecordHeads(t)
	current := runWithTail(t, s, canonical, ExecutionVersion, 1<<20)
	others := []string{"snapshot-" + strings.Repeat("a", 64) + ".json", "admitted-" + strings.Repeat("b", 64) + ".json",
		"qualification-" + strings.Repeat("c", 64) + ".json", approvalRecord(strings.Repeat("d", 64))}
	for _, name := range others {
		plantOld(t, s, name, map[string]any{"version": 1, "project": canonical})
	}
	reads := readsOf(s)
	if _, err := s.Approval(project); err != nil {
		t.Fatalf("a current run with a broken rest refused its project: %v", err)
	}
	got := reads()
	if got[current] != 1 {
		t.Fatalf("the current run was read %d times; want once", got[current])
	}
	for _, name := range others {
		if got[name] != 0 {
			t.Errorf("the lookup read %s, which no check of this project needs", name)
		}
	}

	old := runWithTail(t, s, canonical, ExecutionVersion-1, 1<<20)
	_, err := s.Approval(project)
	wantOldRecords(t, err, old)
}

// BenchmarkOldRecordScan is the scan behind every project lookup over a store of 5,000 runs, as a
// host that has run boxes for months keeps: "cold" is a new process's first lookup, "warm" each one
// after it.
func BenchmarkOldRecordScan(b *testing.B) {
	s, err := Open(filepath.Join(b.TempDir(), "network"), nil)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = s.Close() })
	project, err := canonicalPath(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	resources := strings.Repeat(`{"kind":"container","name":"coop-run","id":"`+strings.Repeat("a", 64)+`"},`, 120)
	record := fmt.Sprintf(`{"version":%d,"revision":"1","id":"x","epoch":"y","project":%q,"resources":[%s{}]}`, ExecutionVersion, project, resources)
	for i := range 5000 {
		if err := os.WriteFile(filepath.Join(s.Path(), fmt.Sprintf("execution-%032x.json", i)), []byte(record), 0o600); err != nil {
			b.Fatal(err)
		}
	}
	for _, run := range []struct {
		name string
		cold bool
	}{{"cold", true}, {"warm", false}} {
		b.Run(run.name, func(b *testing.B) {
			for b.Loop() {
				if run.cold {
					recordHeads.Lock()
					recordHeads.m = nil
					recordHeads.Unlock()
				}
				if found, err := s.oldRecordsFor(project); err != nil || found != nil {
					b.Fatal(found, err)
				}
			}
		})
	}
}
