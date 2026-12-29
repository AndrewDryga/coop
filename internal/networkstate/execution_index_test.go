package networkstate

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/randid"
)

// writeRun publishes a valid copy of base as another run of project, the way a Coop that keeps no
// run index would: the record only.
func writeRun(t testing.TB, s *Store, base Execution, project string, started time.Time) string {
	t.Helper()
	record := base
	record.ID, record.Project, record.StartedAt = randomExecutionID(), project, started.UTC()
	record.Snapshot.RunID, record.Artifact.Name = record.ID, "artifacts-"+record.ID
	record.Resources = slices.Clone(base.Resources)
	for i := range record.Resources {
		record.Resources[i].Name = "coop-net-" + record.ID + "-" + record.Resources[i].Role
	}
	if err := validExecution(record); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.publish("execution-"+record.ID+".json", data, false); err != nil {
		t.Fatal(err)
	}
	return record.ID
}

// countingEvidence opens the store's evidence and counts each run record it reads.
func countingEvidence(t testing.TB, s *Store) (*Evidence, *atomic.Int64) {
	t.Helper()
	evidence, err := OpenEvidence(s.Path(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = evidence.Close() })
	reads := &atomic.Int64{}
	evidence.files.onRead = func(name string) {
		if strings.HasPrefix(name, "execution-") {
			reads.Add(1)
		}
	}
	return evidence, reads
}

func indexedIDs(t *testing.T, evidence *Evidence) []string {
	t.Helper()
	page, err := evidence.ExecutionIndex()
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, run := range page.Runs {
		ids = append(ids, run.ID)
	}
	return ids
}

func folderIDs(t *testing.T, evidence *Evidence) []string {
	t.Helper()
	ids, err := evidence.ExecutionIDs()
	if err != nil {
		t.Fatal(err)
	}
	return ids
}

// One project's listing reads that project's records only: the index names whose run each is, and
// the records the listing shows are read and checked.
func TestRunIndexListsOneProjectReadingOnlyItsRecords(t *testing.T) {
	s, base := executionFixture(t)
	now := time.Now()
	projects := []string{"/projects/a", "/projects/b", "/projects/c"}
	mine := map[string]bool{}
	for i := range 30 {
		id := writeRun(t, s, base, projects[i%3], now.Add(time.Duration(i)*time.Second))
		if i%3 == 0 {
			mine[id] = true
		}
	}
	evidence, reads := countingEvidence(t, s)
	first, err := evidence.ExecutionIndex()
	if err != nil || len(first.Runs) != 31 || first.Incomplete || reads.Load() != 30 {
		t.Fatalf("a store with no index = %d runs, %d reads, %v; want the 30 records written without the index read once", len(first.Runs), reads.Load(), err)
	}
	reads.Store(0)
	again, err := evidence.ExecutionIndex()
	if err != nil || !slices.Equal(again.Runs, first.Runs) || reads.Load() != 0 {
		t.Fatalf("an indexed store = %d runs, %d reads, %v; want the same runs and no record read", len(again.Runs), reads.Load(), err)
	}
	var runs []IndexedExecution
	for _, run := range again.Runs {
		if run.Project == projects[0] {
			runs = append(runs, run)
		}
	}
	listed := evidence.ConfirmExecutions(runs)
	if reads.Load() != int64(len(mine)) || len(listed.Executions) != len(mine) || listed.Incomplete {
		t.Fatalf("one project's listing read %d records for %d runs", reads.Load(), len(listed.Executions))
	}
	for _, summary := range listed.Executions {
		if !mine[summary.ID] || summary.Project != projects[0] {
			t.Fatalf("listed %+v, which is not this project's", summary)
		}
	}
}

// The folder says which runs exist: a run written without an index update is read and indexed, and
// a removed one leaves the listing and then the index, whatever the index says.
func TestRunIndexFollowsRunsAddedAndRemovedWithoutIt(t *testing.T) {
	s, base := executionFixture(t)
	evidence, reads := countingEvidence(t, s)
	if ids := indexedIDs(t, evidence); !slices.Equal(ids, []string{base.ID}) {
		t.Fatalf("indexed = %v", ids)
	}
	added := writeRun(t, s, base, "/projects/added", time.Now())
	reads.Store(0)
	if ids := indexedIDs(t, evidence); !slices.Equal(ids, folderIDs(t, evidence)) || !slices.Contains(ids, added) || reads.Load() != 1 {
		t.Fatalf("after a run added without the index = %v, %d reads; want it found with one read", ids, reads.Load())
	}
	if err := os.Remove(filepath.Join(s.Path(), "execution-"+base.ID+".json")); err != nil {
		t.Fatal(err)
	}
	reads.Store(0)
	if ids := indexedIDs(t, evidence); !slices.Equal(ids, []string{added}) || reads.Load() != 0 {
		t.Fatalf("after a run removed = %v, %d reads; want only %s and no read", ids, reads.Load(), added)
	}
	cached := s.loadRunIndex(s.key)
	if _, stale := cached[base.ID]; stale || len(cached) != 1 {
		t.Fatalf("the index still names the removed run: %v", cached)
	}
}

// A run created through the store is indexed when it starts, so the next listing reads nothing.
func TestRunIndexNamesARunWhenItStarts(t *testing.T) {
	s, base := executionFixture(t)
	evidence, reads := countingEvidence(t, s)
	_ = indexedIDs(t, evidence)
	created, err := executionSmoke(t, s).CreateExecution(context.Background(), ExecutionSpec{Project: base.Project, PolicyFingerprint: base.Snapshot.PolicyFingerprint,
		Runtime: base.Runtime, DaemonID: base.DaemonID, Endpoint: base.Endpoint, GatewayImage: base.GatewayImage, ClientImage: base.ClientImage})
	if err != nil {
		t.Fatal(err)
	}
	reads.Store(0)
	if ids := indexedIDs(t, evidence); !slices.Contains(ids, created.ID) || len(ids) != 2 || reads.Load() != 0 {
		t.Fatalf("after a run started = %v, %d reads; want it listed with no read", ids, reads.Load())
	}
}

// An index that is damaged, from an older version, or signed by anyone without this store's key is
// read as no index: the records are read whole and the index is rebuilt from them. A crafted index
// that gives another project's run to this project neither moves the run nor invents one.
func TestRunIndexRebuildsADamagedOrForeignIndex(t *testing.T) {
	s, base := executionFixture(t)
	other := writeRun(t, s, base, "/projects/other", time.Now())
	evidence, reads := countingEvidence(t, s)
	want, err := evidence.ExecutionIndex()
	if err != nil {
		t.Fatal(err)
	}
	crafted, _ := json.Marshal([]IndexedExecution{
		{ID: base.ID, Project: base.Project, StartedAt: base.StartedAt},
		{ID: other, Project: base.Project, StartedAt: base.StartedAt},
		{ID: strings.Repeat("e", 32), Project: base.Project, StartedAt: base.StartedAt},
	})
	foreign, _ := json.Marshal(runIndexFile{Version: runIndexVersion, MAC: runIndexMAC(randid.Bytes(32), crafted), Runs: crafted})
	stale, _ := json.Marshal(runIndexFile{Version: runIndexVersion + 1, MAC: runIndexMAC(s.key, crafted), Runs: crafted})
	for name, data := range map[string][]byte{"damaged": []byte("{not json"), "foreign key": foreign, "other version": stale, "empty": nil} {
		t.Run(name, func(t *testing.T) {
			if err := os.WriteFile(filepath.Join(s.Path(), runIndexName), data, 0o600); err != nil {
				t.Fatal(err)
			}
			reads.Store(0)
			got, err := evidence.ExecutionIndex()
			if err != nil || !slices.Equal(got.Runs, want.Runs) || reads.Load() != 2 {
				t.Fatalf("listing over a %s index = %+v, %d reads, %v; want %+v from both records", name, got.Runs, reads.Load(), err, want.Runs)
			}
			reads.Store(0)
			if got, _ := evidence.ExecutionIndex(); !slices.Equal(got.Runs, want.Runs) || reads.Load() != 0 {
				t.Fatalf("the %s index was not rebuilt: %d reads", name, reads.Load())
			}
		})
	}
}

// With owner.key gone the index can be neither trusted nor signed: every record is read, and the
// listing writes nothing.
func TestRunIndexWithoutTheKeyReadsEveryRecordAndWritesNothing(t *testing.T) {
	s, base := executionFixture(t)
	_ = writeRun(t, s, base, "/projects/other", time.Now())
	if err := os.Remove(filepath.Join(s.Path(), "owner.key")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(s.Path(), runIndexName)); err != nil {
		t.Fatal(err)
	}
	evidence, reads := countingEvidence(t, s)
	for range 2 {
		reads.Store(0)
		if ids := indexedIDs(t, evidence); len(ids) != 2 || reads.Load() != 2 {
			t.Fatalf("keyless listing = %v, %d reads", ids, reads.Load())
		}
	}
	if _, err := os.Lstat(filepath.Join(s.Path(), runIndexName)); !os.IsNotExist(err) {
		t.Fatalf("a keyless listing wrote an index: %v", err)
	}
}

// A record that cannot be read has no entry, so every listing reads it again and counts it, as the
// full census does.
func TestRunIndexCountsAnUnreadableRecordEveryTime(t *testing.T) {
	s, _ := executionFixture(t)
	bad := "execution-" + strings.Repeat("0", 32) + ".json"
	if err := os.WriteFile(filepath.Join(s.Path(), bad), []byte("invalid"), 0o600); err != nil {
		t.Fatal(err)
	}
	evidence, _ := countingEvidence(t, s)
	for range 2 {
		page, err := evidence.ExecutionIndex()
		if err != nil || !page.Incomplete || page.Unreadable != 1 || !slices.Equal(page.UnreadableNames, []string{bad}) || len(page.Runs) != 1 {
			t.Fatalf("listing with an unreadable record = %+v, %v", page, err)
		}
	}
}

// An index signed with the store's own key that gives one project's run to another hides it only
// until a listing reads that record: that listing counts it unreadable instead of showing it, and
// removes the index, so the next listing of either project is rebuilt from the records.
func TestRunIndexSignedButWrongIsCaughtAndRebuilt(t *testing.T) {
	s, base := executionFixture(t)
	moved := writeRun(t, s, base, "/projects/real", time.Now())
	evidence, _ := countingEvidence(t, s)
	if _, err := evidence.ExecutionIndex(); err != nil {
		t.Fatal(err)
	}
	cached := s.loadRunIndex(s.key)
	entry := cached[moved]
	entry.Project = "/projects/claimed"
	if err := s.updateRunIndex(s.key, []IndexedExecution{entry}, nil, true); err != nil {
		t.Fatal(err)
	}
	project := func(name string) []IndexedExecution {
		t.Helper()
		page, err := evidence.ExecutionIndex()
		if err != nil {
			t.Fatal(err)
		}
		var runs []IndexedExecution
		for _, run := range page.Runs {
			if run.Project == name {
				runs = append(runs, run)
			}
		}
		return runs
	}
	if runs := project("/projects/real"); len(runs) != 0 {
		t.Fatalf("the signed index was not used: %+v", runs)
	}
	claimed := evidence.ConfirmExecutions(project("/projects/claimed"))
	if len(claimed.Executions) != 0 || !claimed.Incomplete || claimed.Unreadable != 1 ||
		!slices.Equal(claimed.UnreadableNames, []string{"execution-" + moved + ".json"}) {
		t.Fatalf("the claiming project's listing = %+v; want the run counted unreadable, not shown", claimed)
	}
	if _, err := os.Lstat(filepath.Join(s.Path(), runIndexName)); !os.IsNotExist(err) {
		t.Fatalf("the disagreeing index was kept: %v", err)
	}
	real := evidence.ConfirmExecutions(project("/projects/real"))
	if len(real.Executions) != 1 || real.Executions[0].ID != moved || real.Incomplete {
		t.Fatalf("after the rebuild the run's own project lists %+v", real)
	}
	if again := evidence.ConfirmExecutions(project("/projects/claimed")); len(again.Executions) != 0 || again.Incomplete {
		t.Fatalf("after the rebuild the claiming project lists %+v", again)
	}
}

// A run's start never waits on the index: with its lock held elsewhere the start skips the index,
// and the next listing reads that one record.
func TestRunIndexStartDoesNotWaitForItsLock(t *testing.T) {
	s, base := executionFixture(t)
	evidence, reads := countingEvidence(t, s)
	_ = indexedIDs(t, evidence)
	held, release := make(chan struct{}), make(chan struct{})
	go func() {
		_ = s.lockFile(context.Background(), runIndexLock, func() error {
			close(held)
			<-release
			return nil
		})
	}()
	<-held
	began := time.Now()
	created, err := executionSmoke(t, s).CreateExecution(context.Background(), ExecutionSpec{Project: base.Project, PolicyFingerprint: base.Snapshot.PolicyFingerprint,
		Runtime: base.Runtime, DaemonID: base.DaemonID, Endpoint: base.Endpoint, GatewayImage: base.GatewayImage, ClientImage: base.ClientImage})
	close(release)
	if err != nil {
		t.Fatal(err)
	}
	if waited := time.Since(began); waited > time.Second {
		t.Fatalf("the start waited %s for the index lock", waited)
	}
	reads.Store(0)
	if ids := indexedIDs(t, evidence); !slices.Contains(ids, created.ID) || reads.Load() != 1 {
		t.Fatalf("after a start that skipped the index = %v, %d reads; want it found with one read", ids, reads.Load())
	}
}

// Runs started while others list are each found: a listing that rewrites the index merges what the
// starts added meanwhile instead of replacing it, and a start that skipped the index is read.
func TestRunIndexStaysCompleteWhileRunsStart(t *testing.T) {
	s, base := executionFixture(t)
	evidence, _ := countingEvidence(t, s)
	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			if _, err := evidence.ExecutionIndex(); err != nil {
				t.Error(err)
				return
			}
		}
	})
	for range 3 {
		wg.Go(func() {
			for range 5 {
				if _, err := executionSmoke(t, s).CreateExecution(context.Background(), ExecutionSpec{Project: base.Project, PolicyFingerprint: base.Snapshot.PolicyFingerprint,
					Runtime: base.Runtime, DaemonID: base.DaemonID, Endpoint: base.Endpoint, GatewayImage: base.GatewayImage, ClientImage: base.ClientImage}); err != nil {
					t.Error(err)
				}
			}
		})
	}
	// Wait for the starts, then for the lister.
	for len(folderIDs(t, evidence)) < 16 && !t.Failed() {
		time.Sleep(5 * time.Millisecond)
	}
	close(stop)
	wg.Wait()
	// A start that found the index busy skipped it, so the first listing may read those records;
	// it saves them, and the next reads none.
	fresh, reads := countingEvidence(t, s)
	if ids := indexedIDs(t, fresh); !slices.Equal(ids, folderIDs(t, fresh)) || len(ids) != 16 {
		t.Fatalf("after concurrent starts the listing = %d runs, want all 16", len(ids))
	}
	reads.Store(0)
	if ids := indexedIDs(t, fresh); len(ids) != 16 || reads.Load() != 0 {
		t.Fatalf("the listing after that = %d runs, %d reads; want every run indexed", len(ids), reads.Load())
	}
}

// BenchmarkRunListing measures one project's listing of its 25 newest runs on a host with 5,000
// runs across 50 projects: the full census the listing used before, against the index.
func BenchmarkRunListing(b *testing.B) {
	s, base := executionFixture(b)
	if err := os.Remove(filepath.Join(s.Path(), "execution-"+base.ID+".json")); err != nil {
		b.Fatal(err)
	}
	now := time.Now()
	for i := range 5000 {
		writeRun(b, s, base, fmt.Sprintf("/projects/p%02d", i%50), now.Add(time.Duration(i)*time.Second))
	}
	evidence, err := OpenEvidence(s.Path(), nil)
	if err != nil {
		b.Fatal(err)
	}
	defer evidence.Close()
	project := "/projects/p07"
	newest := func(runs []IndexedExecution) []IndexedExecution {
		var mine []IndexedExecution
		for _, run := range runs {
			if run.Project == project {
				mine = append(mine, run)
			}
		}
		slices.SortStableFunc(mine, func(x, y IndexedExecution) int { return y.StartedAt.Compare(x.StartedAt) })
		return mine[:min(len(mine), 25)]
	}
	b.Run("census", func(b *testing.B) {
		for b.Loop() {
			page, err := evidence.ExecutionInventory()
			if err != nil || len(page.Executions) != 5000 {
				b.Fatal(err)
			}
		}
	})
	if _, err := evidence.ExecutionIndex(); err != nil { // build the index once, as the first listing does
		b.Fatal(err)
	}
	b.Run("index", func(b *testing.B) {
		for b.Loop() {
			page, err := evidence.ExecutionIndex()
			if err != nil || len(page.Runs) != 5000 {
				b.Fatal(err)
			}
			if listed := evidence.ConfirmExecutions(newest(page.Runs)); len(listed.Executions) != 25 {
				b.Fatal("listed", len(listed.Executions))
			}
		}
	})
}

// A reader of recent runs opens no record that was last written before them.
func TestVisitExecutionsLeavesOlderRecordsUnread(t *testing.T) {
	s, base := executionFixture(t)
	now := time.Now()
	recent := writeRun(t, s, base, "/projects/a", now)
	for range 20 {
		old := filepath.Join(s.Path(), "execution-"+writeRun(t, s, base, "/projects/a", now.Add(-72*time.Hour))+".json")
		if err := os.Chtimes(old, now.Add(-48*time.Hour), now.Add(-48*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	evidence, reads := countingEvidence(t, s)
	visited := map[string]bool{}
	visit := func(record Execution) { visited[record.ID] = true }
	older := func(_ string, written time.Time) bool { return written.Before(now.Add(-24 * time.Hour)) }
	// The fixture's own run is recent too.
	if unreadable, err := evidence.VisitExecutions(older, visit); err != nil || unreadable != 0 || reads.Load() != 2 || len(visited) != 2 || !visited[recent] {
		t.Fatalf("visited %d runs with %d reads, %d unreadable, %v; want the 2 recent ones alone", len(visited), reads.Load(), unreadable, err)
	}
	reads.Store(0)
	if _, err := evidence.VisitExecutions(nil, visit); err != nil || reads.Load() != 22 || len(visited) != 22 {
		t.Fatalf("with no limit visited %d runs with %d reads, %v; want all 22", len(visited), reads.Load(), err)
	}
}
