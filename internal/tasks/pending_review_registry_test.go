package tasks

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
)

// An update replaces the record without retiring its review debt. On btrfs, even a
// same-byte rename used to make a concurrent directory scan miss that record.
func TestPendingReviewScansNeverLoseARewrittenRecord(t *testing.T) {
	t.Setenv(TestLeaseAuthorityRootEnv, t.TempDir())
	repo, root, _, assignment, done, plan := pendingReviewTestCompletion(t)
	if err := assignment.Lease.MarkCompletedForReview(repo, done, plan, false); err != nil {
		t.Fatal(err)
	}
	if err := assignment.Lease.Release(); err != nil {
		t.Fatal(err)
	}
	record, exists, err := readPendingReviewRecord(root, done.ID)
	if err != nil || !exists {
		t.Fatalf("pending review = %v, %v", exists, err)
	}
	for _, test := range []struct {
		name string
		scan func() ([]PendingReviewRecord, error)
	}{
		{"workspace", func() ([]PendingReviewRecord, error) { return workspacePendingReviews(plan.Workspace) }},
		{"subjects", func() ([]PendingReviewRecord, error) { return pendingReviewSubjects(repo, root) }},
		{"load", func() ([]PendingReviewRecord, error) {
			cohort, err := LoadPendingReviews(repo, []string{root})
			return cohort.Subjects, err
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			stop := make(chan struct{})
			failures := make(chan error, 2)
			var readers sync.WaitGroup
			var scans atomic.Int64
			for range 2 {
				readers.Add(1)
				go func() {
					defer readers.Done()
					for {
						select {
						case <-stop:
							return
						default:
						}
						records, err := test.scan()
						scans.Add(1)
						if err != nil {
							failures <- err
							return
						}
						if len(records) != 1 || records[0].Task.Ref != record.Task.Ref {
							failures <- fmt.Errorf("scan returned %d records, want the unchanged review of %s", len(records), done.ID)
							return
						}
					}
				}()
			}
			for range 400 {
				if err := writePendingReviewRecord(root, record); err != nil {
					t.Error(err)
					break
				}
			}
			close(stop)
			readers.Wait()
			close(failures)
			for err := range failures {
				t.Error(err)
			}
			if scans.Load() == 0 {
				t.Fatal("no concurrent scan ran")
			}
			t.Logf("scanned %d times while rewriting the review record", scans.Load())
		})
	}
}
