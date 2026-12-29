package networkstate

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/randid"
)

// The run index caches each retained run's project and start time, the two fields a listing selects
// and orders runs by, so one project's listing reads only that project's records. The records stay
// the source of truth:
//   - which runs exist is always the folder's listing; an index entry with no record is dropped and
//     a record with no entry is read, so a run added or removed without an index update is still
//     found or gone;
//   - both fields are fixed when the run is created, so an entry for a run that exists cannot go
//     stale. A run's mutable state (finished, cleanup) is not cached: it is read from the record of
//     every run a listing shows;
//   - the file is keyed with owner.key, so an index nobody with the key wrote (crafted, damaged, or
//     written under a replaced key) is ignored and rebuilt from the records, at the cost of speed;
//   - an index signed with the key that still disagrees with a record (a bug, or someone holding
//     the key) is caught when a listing reads that record: the listing counts it as unreadable and
//     removes the index, and the next listing rebuilds it. Until then the run is missing from its
//     own project's listing; someone holding the key could rewrite the record itself as well.
//
// The index is published like any record, so it is bounded by maxPrivateRecordBytes: about 30,000
// runs. Past that it cannot be saved, and every listing reads every record, as before it existed.
const (
	runIndexName    = "run-index.json"
	runIndexLock    = "run-index-lock"
	runIndexVersion = 1
)

// IndexedExecution is one run as the index names it.
type IndexedExecution struct {
	ID        string    `json:"id"`
	Project   string    `json:"project"`
	StartedAt time.Time `json:"started_at"`
}

// ExecutionIndexPage is every retained run's project and start time, sorted by id. Like
// ExecutionInventory it says when a record could not be read: such a run is not listed, and is
// read again by the next listing.
type ExecutionIndexPage struct {
	Runs            []IndexedExecution
	Incomplete      bool
	Unreadable      int
	UnreadableNames []string
}

type runIndexFile struct {
	Version int             `json:"version"`
	MAC     string          `json:"mac"`
	Runs    json.RawMessage `json:"runs"`
}

func runIndexMAC(key, runs []byte) string {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte("network-run-index-v1\x00"))
	_, _ = mac.Write(runs)
	return hex.EncodeToString(mac.Sum(nil))
}

// ExecutionIndex lists every retained run's project and start time. It reads only the records the
// index does not name, then rewrites the index when the folder differs from it. Without owner.key it
// neither trusts nor writes an index, and reads every record.
func (e *Evidence) ExecutionIndex() (ExecutionIndexPage, error) {
	// The index first: a run is indexed only after its record is published and an id is never
	// reused, so an entry the folder listed next lacks is a removed run, not one that just started.
	key := e.indexKey()
	cached := e.files.loadRunIndex(key)
	ids, invalid, err := e.executionNames()
	if err != nil {
		return ExecutionIndexPage{}, err
	}
	var page ExecutionIndexPage
	if len(invalid) != 0 {
		page.Incomplete, page.Unreadable, page.UnreadableNames = true, len(invalid), invalid
	}
	present := make(map[string]bool, len(ids))
	var missing []string
	for _, id := range ids {
		present[id] = true
		if _, ok := cached[id]; !ok {
			missing = append(missing, id)
		}
	}
	read := e.files.summaries(missing, nil)
	page.Incomplete = page.Incomplete || read.Incomplete
	page.Unreadable += read.Unreadable
	page.UnreadableNames = append(page.UnreadableNames, read.UnreadableNames...)
	var added []IndexedExecution
	for _, summary := range read.Executions {
		added = append(added, IndexedExecution{ID: summary.ID, Project: summary.Project, StartedAt: summary.StartedAt})
	}
	var gone []string
	for id := range cached {
		if !present[id] {
			gone = append(gone, id)
		}
	}
	for _, id := range ids {
		if entry, ok := cached[id]; ok {
			page.Runs = append(page.Runs, entry)
		}
	}
	page.Runs = append(page.Runs, added...)
	slices.SortFunc(page.Runs, func(a, b IndexedExecution) int { return strings.Compare(a.ID, b.ID) })
	if key != nil && (len(added) != 0 || len(gone) != 0) {
		// Best effort: a listing that could not save its work is still complete, and the next one
		// reads the same records again.
		_ = e.files.updateRunIndex(key, page.Runs, gone, true)
	}
	return page, nil
}

// indexKey is owner.key, read only to check and sign the index; nil when the store has none.
func (e *Evidence) indexKey() []byte {
	key, err := e.files.read("owner.key")
	if err != nil || len(key) != 32 {
		return nil
	}
	return key
}

// loadRunIndex returns the index's entries by id, or nil when there is no index this key signed or
// any entry is malformed.
func (s *Store) loadRunIndex(key []byte) map[string]IndexedExecution {
	if len(key) != 32 {
		return nil
	}
	data, err := s.read(runIndexName)
	if err != nil {
		return nil
	}
	var file runIndexFile
	if json.Unmarshal(data, &file) != nil || file.Version != runIndexVersion || !hmac.Equal([]byte(file.MAC), []byte(runIndexMAC(key, file.Runs))) {
		return nil
	}
	var runs []IndexedExecution
	if json.Unmarshal(file.Runs, &runs) != nil {
		return nil
	}
	entries := make(map[string]IndexedExecution, len(runs))
	for _, run := range runs {
		if _, seen := entries[run.ID]; seen || !randid.IsHex(run.ID, 32) || !filepath.IsAbs(run.Project) ||
			filepath.Clean(run.Project) != run.Project || run.StartedAt.IsZero() {
			return nil
		}
		entries[run.ID] = run
	}
	return entries
}

// updateRunIndex adds runs to the index and drops the ids in gone, under the index's lock. The
// index it finds may name runs created since the caller listed the folder, so it merges rather
// than replaces; one it cannot trust is replaced by runs alone.
// Without wait it tries the lock once and returns errLockBusy when another process holds it.
func (s *Store) updateRunIndex(key []byte, runs []IndexedExecution, gone []string, wait bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), ExecutionLockTimeout)
	defer cancel()
	return s.lockFileMode(ctx, runIndexLock, wait, func() error {
		entries := s.loadRunIndex(key)
		if entries == nil {
			entries = map[string]IndexedExecution{}
		}
		for _, run := range runs {
			entries[run.ID] = run
		}
		for _, id := range gone {
			delete(entries, id)
		}
		sorted := slices.SortedFunc(maps.Values(entries), func(a, b IndexedExecution) int { return strings.Compare(a.ID, b.ID) })
		body, err := json.Marshal(sorted)
		if err != nil {
			return err
		}
		if bytes.Equal(body, []byte("null")) {
			body = []byte("[]")
		}
		data, err := json.Marshal(runIndexFile{Version: runIndexVersion, MAC: runIndexMAC(key, body), Runs: body})
		if err != nil {
			return err
		}
		return s.publish(runIndexName, data, true)
	})
}

// indexExecution adds a run that was just created to the index. It never waits: a busy index or a
// failure costs the next listing one record read and never delays the launch.
func (s *Store) indexExecution(record Execution) {
	if len(s.key) != 32 {
		return
	}
	_ = s.updateRunIndex(s.key, []IndexedExecution{{ID: record.ID, Project: record.Project, StartedAt: record.StartedAt}}, nil, false)
}

// forgetRunIndex removes the index, so the next listing rebuilds it from the records.
func (s *Store) forgetRunIndex() error {
	ctx, cancel := context.WithTimeout(context.Background(), ExecutionLockTimeout)
	defer cancel()
	return s.lockFile(ctx, runIndexLock, func() error { return s.removeRecord(runIndexName) })
}

// ConfirmExecutions reads and validates the records of runs an index listing named, at most four
// at a time, and lists them in the order given. A record gone since the folder was listed is not
// listed; one that cannot be read is counted and named. So is one whose project or start differs
// from the index's: the index is then removed, so the next listing rebuilds it from the records.
func (e *Evidence) ConfirmExecutions(runs []IndexedExecution) ExecutionPage {
	ids := make([]string, 0, len(runs))
	for _, run := range runs {
		ids = append(ids, run.ID)
	}
	read := e.files.summaries(ids, nil)
	indexed := make(map[string]IndexedExecution, len(runs))
	for _, run := range runs {
		indexed[run.ID] = run
	}
	page := ExecutionPage{Incomplete: read.Incomplete, Unreadable: read.Unreadable, UnreadableNames: read.UnreadableNames}
	conflict := false
	for _, summary := range read.Executions {
		if run := indexed[summary.ID]; run.Project != summary.Project || !run.StartedAt.Equal(summary.StartedAt) {
			conflict = true
			page.Incomplete, page.Unreadable = true, page.Unreadable+1
			page.UnreadableNames = append(page.UnreadableNames, "execution-"+summary.ID+".json")
			continue
		}
		page.Executions = append(page.Executions, summary)
	}
	if conflict {
		_ = e.files.forgetRunIndex() // best effort: a failure leaves the next listing to find it again
	}
	return page
}
