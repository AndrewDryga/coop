package tasks

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// A scan can keep a todo path while another fork publishes its owner and moves the folder.
// Only the same canonical instance may recover from that stale path. A folder that is there but
// is not that instance means the claim was made on an earlier folder (stale); a folder still
// missing may be moving, so it is never read as one.
func TestTaskOwnerLookupAfterLifecycleMove(t *testing.T) {
	const earlier = "on an earlier folder of this task"
	for _, tc := range []struct {
		name    string
		change  func(*testing.T, string, Item)
		owned   bool
		stale   bool
		wantErr string
	}{
		{name: "same instance", owned: true},
		{name: "missing task", wantErr: filepath.Join(StateTodo, "alpha"), change: func(t *testing.T, _ string, item Item) {
			moveOwnerFixtureAside(t, item)
		}},
		{name: "copied task", stale: true, wantErr: earlier, change: func(t *testing.T, _ string, item Item) {
			original := moveOwnerFixtureAside(t, item)
			if err := os.CopyFS(item.Dir, os.DirFS(original)); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "recreated identity", stale: true, wantErr: earlier, change: func(t *testing.T, _ string, item Item) {
			body, err := json.Marshal(taskIdentityRecord{Version: taskIdentityVersion, ID: newDurableIdentity(), CreatedAt: time.Now().UTC()})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(item.Dir, TaskIdentityFile), body, 0o644); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "missing identity", stale: true, wantErr: earlier, change: func(t *testing.T, _ string, item Item) {
			if err := os.Remove(filepath.Join(item.Dir, TaskIdentityFile)); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "corrupt identity", wantErr: "unexpected EOF", change: func(t *testing.T, _ string, item Item) {
			if err := os.WriteFile(filepath.Join(item.Dir, TaskIdentityFile), []byte("{"), 0o644); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "duplicate task", wantErr: "multiple lifecycle states", change: func(t *testing.T, root string, item Item) {
			if err := os.MkdirAll(filepath.Join(root, StateBlocked), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.CopyFS(filepath.Join(root, StateBlocked, item.ID), os.DirFS(item.Dir)); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "linked task", wantErr: "not a real directory", change: func(t *testing.T, _ string, item Item) {
			original := moveOwnerFixtureAside(t, item)
			if err := os.Symlink(original, item.Dir); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "tasks")
			stale := taskForLease(t, root, StateTodo, "alpha")
			instance, err := EnsureTaskInstance(root, stale)
			if err != nil {
				t.Fatal(err)
			}
			record := TaskOwnerRecord{
				Version: taskOwnershipRecordVersion, TaskID: stale.ID, Kind: TaskOwnerHuman, Task: &instance,
				Source: taskOwnerSourceInteractiveClaim, User: "ada", Host: "host", ClaimedAt: testLeaseOwner().Now(),
			}
			if err := writeTaskOwnerRecord(root, record); err != nil {
				t.Fatal(err)
			}
			if err := MoveTaskDir(root, stale, StateInProgress); err != nil {
				t.Fatal(err)
			}
			current := stale
			current.State = StateInProgress
			current.Dir = filepath.Join(root, StateInProgress, stale.ID)
			if tc.change != nil {
				tc.change(t, root, current)
			}
			got, owned, err := readTaskOwnerRecordOf(root, stale)
			if tc.owned {
				if err != nil || !owned || got.Task == nil || !sameTaskInstance(instance, *got.Task) {
					t.Errorf("owner after move = %+v, owned=%v, err=%v", got, owned, err)
				}
			} else if err == nil || owned || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("denial = owner=%+v, owned=%v, err=%v; want error containing %q", got, owned, err, tc.wantErr)
			}
			if _, stale := staleClaim(err); stale != tc.stale {
				t.Errorf("claim on an earlier folder = %v, want %v (err %v)", stale, tc.stale, err)
			}
			retained, owned, err := readTaskOwnerRecordUnvalidated(root, stale.ID)
			if err != nil || !owned || !reflect.DeepEqual(record, retained) {
				t.Errorf("lookup changed owner record: got=%+v, owned=%v, err=%v", retained, owned, err)
			}
		})
	}
}

func moveOwnerFixtureAside(t *testing.T, item Item) string {
	t.Helper()
	original := filepath.Join(t.TempDir(), item.ID)
	if err := os.Rename(item.Dir, original); err != nil {
		t.Fatal(err)
	}
	return original
}
