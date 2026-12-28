package tasks

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func testLeaseOwner() TaskLeaseOwner {
	return TaskLeaseOwner{
		RunID: "test-run", PID: 4242, Provider: "codex", Target: "codex:gpt-test@work",
		Now: func() time.Time { return time.Date(2026, 7, 14, 12, 0, 0, 0, time.UTC) },
	}
}

func taskCompletionReceipt(root string, task Item) (leaseCompletionReceipt, bool) {
	receipt, ok, _ := inspectTaskCompletionReceipt(root, task)
	return receipt, ok
}

func taskCompletionRecorded(root string, task Item) bool {
	_, ok := taskCompletionReceipt(root, task)
	return ok
}

// taskOwned reads a task's durable claim record for a test assertion, failing the test outright on
// a read error (a corrupt/mismatched record must never be silently treated as "no owner" — see
// ReadTaskOwnerRecord) rather than being mistaken for the common "never claimed" case.
func taskOwned(t *testing.T, root, id string) (TaskOwnerRecord, bool) {
	t.Helper()
	rec, ok, err := ReadTaskOwnerRecord(root, id)
	if err != nil {
		t.Fatalf("readTaskOwnerRecord(%s): %v", id, err)
	}
	return rec, ok
}

func taskForLease(t *testing.T, root, state, id string) Item {
	t.Helper()
	writeTaskFile(t, filepath.Join(root, state, id, "task.md"), "# "+id+"\n")
	item, ok := mustCurrentTask(t, root, id)
	if !ok {
		t.Fatalf("could not read task %s", id)
	}
	return item
}

func testAuditReopenRecord(id, generation string) AuditReopenRecord {
	return AuditReopenRecord{
		Version: auditReopenVersion, Generation: generation, TaskID: id,
		BaselineHead: strings.Repeat("a", 40),
		Subject:      AuditReopenCommit{TaskID: id, ChangeTree: "subject-tree"},
		History: []AuditReopenCommit{{
			TaskID: "descendant", ChangeTree: "descendant-tree",
		}},
	}
}

func writeRawAuditReopenRecord(t *testing.T, root, id string, body []byte) []byte {
	t.Helper()
	name, err := auditReopenRecordName(root, id)
	if err != nil {
		t.Fatal(err)
	}
	registry, err := OpenLeaseAuthorityRoot()
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	body = append(append([]byte(nil), body...), '\n')
	if err := AtomicWriteTaskFile(registry, name, body); err != nil {
		t.Fatal(err)
	}
	return body
}

func leaseAuthorityBytes(t *testing.T, root, id string) []byte {
	t.Helper()
	authority, err := OpenLeaseAuthority(root, id, false)
	if err != nil {
		t.Fatal(err)
	}
	defer authority.Close()
	if _, err := authority.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(authority)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func seedCompletionReceiptBytes(t *testing.T, root string, task Item) []byte {
	t.Helper()
	authority, err := lockLeaseAuthority(root, task.ID, true, syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := completionReceiptFor(task.Dir)
	if err != nil {
		_ = unlockLeaseFile(authority)
		t.Fatal(err)
	}
	receipt.Nonce = "0123456789abcdef0123456789abcdef"
	if err := writeLeaseCompletionReceiptValue(authority, receipt); err != nil {
		_ = unlockLeaseFile(authority)
		t.Fatal(err)
	}
	if err := unlockLeaseFile(authority); err != nil {
		t.Fatal(err)
	}
	return leaseAuthorityBytes(t, root, task.ID)
}

// A reboot renumbers the volume, so a receipt the host accepted before it records another device.
// It must still name the same archive; a genuinely different folder at the same path — a new inode —
// must not inherit it.
func TestCompletionReceiptSurvivesADeviceRenumberButNotAReplacedFolder(t *testing.T) {
	root := t.TempDir()
	task := taskForLease(t, root, StateDone, "receipted-before-reboot")
	authority, err := lockLeaseAuthority(root, task.ID, true, syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := completionReceiptFor(task.Dir)
	if err != nil {
		t.Fatal(err)
	}
	receipt.Device++ // accepted before the volume was remounted with a new number
	receipt.Nonce = "0123456789abcdef0123456789abcdef"
	if err := writeLeaseCompletionReceiptValue(authority, receipt); err != nil {
		t.Fatal(err)
	}
	if err := unlockLeaseFile(authority); err != nil {
		t.Fatal(err)
	}
	if !taskCompletionRecorded(root, task) {
		t.Fatal("a device renumber voided the host-accepted completion receipt")
	}

	aside := task.Dir + ".replaced"
	if err := os.Rename(task.Dir, aside); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(filepath.Join(aside, "task.md"))
	if err != nil {
		t.Fatal(err)
	}
	writeTaskFile(t, filepath.Join(task.Dir, "task.md"), string(body))
	if taskCompletionRecorded(root, task) {
		t.Fatal("a replaced folder at the same path inherited the completion receipt")
	}
}

func TestAuditReopenRecordVersionsFailClosed(t *testing.T) {
	t.Run("new record requires baseline and non-nil history", func(t *testing.T) {
		record := testAuditReopenRecord("new", "generation")
		record.History = nil
		if validateAuditReopenRecord(record, record.TaskID) == nil {
			t.Fatal("new record with nil history was accepted")
		}
		record.History = []AuditReopenCommit{}
		record.BaselineHead = ""
		if validateAuditReopenRecord(record, record.TaskID) == nil {
			t.Fatal("new record without baseline HEAD was accepted")
		}
	})
	t.Run("unsupported versions cannot authorize lifecycle changes", func(t *testing.T) {
		for _, version := range []int{1, 2, 5} {
			t.Run(fmt.Sprintf("version=%d", version), func(t *testing.T) {
				root := t.TempDir()
				task := taskWithCompletedChecklist(t, root, StateInProgress, fmt.Sprintf("unsupported-%d", version))
				var body []byte
				if version <= 2 {
					pending := ""
					if version == 2 {
						pending = `,"unblock_pending":true`
					}
					body = []byte(fmt.Sprintf(
						`{"version":%d,"generation":"unsupported-generation","task_id":%q,"subject":{"task_id":%q,"change_tree":"subject-tree"},"descendants":[]%s}`,
						version, task.ID, task.ID, pending,
					))
				} else {
					record := testAuditReopenRecord(task.ID, "unsupported-generation")
					record.Version = version
					var err error
					body, err = json.Marshal(record)
					if err != nil {
						t.Fatal(err)
					}
				}
				written := writeRawAuditReopenRecord(t, root, task.ID, body)
				receiptBytes := seedCompletionReceiptBytes(t, root, task)
				if _, ok, err := ReadAuditReopenRecord(root, task.ID); err == nil || ok ||
					!strings.Contains(err.Error(), fmt.Sprintf("unsupported audit reopen record version %d", version)) {
					t.Fatalf("unsupported read = ok=%v err=%v", ok, err)
				}
				lease, _, err := TryTaskLease(root, task, testLeaseOwner())
				if lease != nil || err == nil ||
					!strings.Contains(err.Error(), fmt.Sprintf("unsupported audit reopen record version %d", version)) {
					t.Fatalf("unsupported lease = %#v, %v", lease, err)
				}
				if got := leaseAuthorityBytes(t, root, task.ID); !slices.Equal(got, receiptBytes) {
					t.Fatalf("unsupported lease changed completion receipt: %q, want %q", got, receiptBytes)
				}
				if code, err := tasksFolderMove(root, []string{task.ID}, StateDone, "done"); code != -1 || err == nil || !strings.Contains(err.Error(), fmt.Sprintf("unsupported audit reopen record version %d", version)) {
					t.Fatalf("unsupported completion = code %d err=%v", code, err)
				}
				if current, ok := mustCurrentTask(t, root, task.ID); !ok || current.State != StateInProgress {
					t.Fatalf("unsupported authority moved task: %#v ok=%v", current, ok)
				}
				name, _ := auditReopenRecordName(root, task.ID)
				registry, openErr := OpenLeaseAuthorityRoot()
				if openErr != nil {
					t.Fatal(openErr)
				}
				got, readErr := ReadTaskMetadataFile(registry, name)
				_ = registry.Close()
				if readErr != nil || !slices.Equal(got, written) {
					t.Fatalf("unsupported authority changed: %q err=%v", got, readErr)
				}
			})
		}
	})
	t.Run("unsupported blocked authority cannot unblock", func(t *testing.T) {
		root := t.TempDir()
		task := taskWithCompletedChecklist(t, root, StateBlocked, "unsupported-blocked")
		decision := filepath.Join(task.Dir, "decision.md")
		writeTaskFile(t, decision, "# Decision\n\n**Resolution:** <!-- unresolved -->\n")
		record := testAuditReopenRecord(task.ID, "unsupported-blocked-generation")
		record.Version = 1
		body, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		written := writeRawAuditReopenRecord(t, root, task.ID, body)
		code, err := tasksFolderUnblock("", root, []string{task.ID, "keep the answer"})
		if code != -1 || err == nil || !strings.Contains(err.Error(), "unsupported audit reopen record version 1") ||
			!strings.Contains(err.Error(), "your answer is saved in decision.md") {
			t.Fatalf("unsupported unblock = code %d err=%v", code, err)
		}
		if current, ok := mustCurrentTask(t, root, task.ID); !ok || current.State != StateBlocked {
			t.Fatalf("unsupported unblock moved task: %#v ok=%v", current, ok)
		}
		// The answer outlives the refusal, and the loop's pre-flight still leaves the task to an
		// explicit unblock.
		if answer, err := recordedAnswers(decision); err != nil || answer != "keep the answer" {
			t.Fatalf("unsupported unblock answer = %q, %v; want it saved", answer, err)
		}
		if ids, err := UnblockResolved([]string{root}); err != nil || len(ids) != 0 {
			t.Fatalf("pre-flight unblocked = %v, %v; want the task left blocked", ids, err)
		}
		name, _ := auditReopenRecordName(root, task.ID)
		registry, openErr := OpenLeaseAuthorityRoot()
		if openErr != nil {
			t.Fatal(openErr)
		}
		got, readErr := ReadTaskMetadataFile(registry, name)
		_ = registry.Close()
		if readErr != nil || !slices.Equal(got, written) {
			t.Fatalf("unsupported unblock changed authority: %q err=%v", got, readErr)
		}
	})
	t.Run("pending authority names activation before completion", func(t *testing.T) {
		repo, git := gitRepo(t)
		t.Setenv(TestLeaseAuthorityRootEnv, t.TempDir())
		git("commit", "-q", "--allow-empty", "-m", "base")
		git("commit", "-q", "--allow-empty", "-m", "pending implementation\n\nCoop-Task: pending")
		root := filepath.Join(repo, TasksRoot)
		task := taskWithCompletedChecklist(t, root, StateTodo, "pending")
		record, err := CaptureAuditReopen(repo, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		record.Version = auditReopenPendingVersion
		record.UnblockPending = true
		if err := WriteAuditReopenRecord(root, record); err != nil {
			t.Fatal(err)
		}
		receiptBytes := seedCompletionReceiptBytes(t, root, task)
		lease, _, leaseErr := TryTaskLease(root, task, testLeaseOwner())
		if lease != nil || leaseErr == nil || !strings.Contains(leaseErr.Error(), "non-authorizing pending audit unblock") {
			t.Fatalf("pending lease = %#v err=%v", lease, leaseErr)
		}
		if got := leaseAuthorityBytes(t, root, task.ID); !slices.Equal(got, receiptBytes) {
			t.Fatalf("pending lease changed completion receipt: %q, want %q", got, receiptBytes)
		}
		err = CompleteTrustedTask("", root, task)
		if err == nil || !strings.Contains(err.Error(), "pending audit authority") ||
			!strings.Contains(err.Error(), "coop tasks unblock "+task.ID) {
			t.Fatalf("pending completion error = %v", err)
		}
		code, err := tasksFolderMove(root, []string{task.ID}, StateDone, "done")
		if code != -1 || err == nil ||
			!strings.Contains(err.Error(), "coop tasks unblock "+task.ID) ||
			strings.Contains(err.Error(), "retry: coop tasks done") {
			t.Fatalf("pending tasks done recovery = code %d err %v", code, err)
		}
		current, ok := mustCurrentTask(t, root, task.ID)
		if !ok || current.State != StateTodo {
			t.Fatalf("pending completion moved task: %#v, ok=%v", current, ok)
		}
	})
}

func TestTaskLeaseAuditReopenAuthorityIsScopedConsumedAndNotReusable(t *testing.T) {
	root := t.TempDir()
	first := taskWithCompletedChecklist(t, root, StateInProgress, "first")
	second := taskWithCompletedChecklist(t, root, StateInProgress, "second")
	record := testAuditReopenRecord(first.ID, "generation-one")
	if err := WriteAuditReopenRecord(root, record); err != nil {
		t.Fatal(err)
	}
	// Provider-writable task prose cannot redirect the host record to another task.
	writeTaskFile(t, filepath.Join(second.Dir, "audit-reopen.json"), `{"generation":"generation-one"}`)

	firstLease, _, err := TryTaskLease(root, first, testLeaseOwner())
	if err != nil {
		t.Fatal(err)
	}
	if firstLease.Reopen == nil || firstLease.Reopen.Generation != record.Generation {
		t.Fatalf("first lease reopen = %#v, want %q", firstLease.Reopen, record.Generation)
	}
	if err := MoveTaskDir(root, first, StateDone); err != nil {
		t.Fatal(err)
	}
	done, _ := mustCurrentTask(t, root, first.ID)
	if err := FinalizeQueuedCompletion(QueuedTask{Root: root, Item: done}); err != nil {
		t.Fatal(err)
	}
	if err := firstLease.MarkCompleted(done.Dir); err != nil {
		t.Fatal(err)
	}
	receipt, ok := readLeaseCompletionReceipt(firstLease.authority, done.Dir)
	if !ok || receipt.AuditReopenGeneration != record.Generation {
		t.Fatalf("completion receipt = %#v, ok=%v", receipt, ok)
	}
	if err := firstLease.ConsumeAuditReopen(); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := ReadAuditReopenRecord(root, first.ID); err != nil || ok {
		t.Fatalf("accepted generation remained reusable: ok=%v err=%v", ok, err)
	}
	if err := firstLease.Release(); err != nil {
		t.Fatal(err)
	}

	secondLease, _, err := TryTaskLease(root, second, testLeaseOwner())
	if err != nil {
		t.Fatal(err)
	}
	if secondLease.Reopen != nil {
		t.Fatalf("task-local forgery redirected authority: %#v", secondLease.Reopen)
	}
	if err := secondLease.Release(); err != nil {
		t.Fatal(err)
	}
}

func TestAuditReopenRecordReplacementPreservesHostGeneration(t *testing.T) {
	root := t.TempDir()
	id := "replace-audit-baseline"
	original := testAuditReopenRecord(id, "generation-original")
	if err := WriteAuditReopenRecord(root, original); err != nil {
		t.Fatal(err)
	}
	rebased := original
	rebased.Subject.ChangeTree = "rewritten-subject-tree"
	if err := replaceAuditReopenRecordIfMatches(root, original, rebased); err != nil {
		t.Fatal(err)
	}
	if got, ok, err := ReadAuditReopenRecord(root, id); err != nil || !ok || !reflect.DeepEqual(got, rebased) {
		t.Fatalf("rebased record = %#v, ok=%v err=%v", got, ok, err)
	}

	replacement := rebased
	replacement.Generation = "generation-replaced"
	if err := WriteAuditReopenRecord(root, replacement); err != nil {
		t.Fatal(err)
	}
	secondRebase := rebased
	secondRebase.Subject.ChangeTree = "second-rewrite"
	if err := replaceAuditReopenRecordIfMatches(root, rebased, secondRebase); err == nil {
		t.Fatal("authority replacement was accepted")
	}
	if got, ok, err := ReadAuditReopenRecord(root, id); err != nil || !ok || !reflect.DeepEqual(got, replacement) {
		t.Fatalf("rejected replacement changed host authority: got=%#v ok=%v err=%v", got, ok, err)
	}
}

func TestInterruptedAcceptedCompletionConsumesAuditReopenGeneration(t *testing.T) {
	root := t.TempDir()
	task := taskWithCompletedChecklist(t, root, StateInProgress, "interrupted")
	record := testAuditReopenRecord(task.ID, "generation-crash")
	if err := WriteAuditReopenRecord(root, record); err != nil {
		t.Fatal(err)
	}
	lease, _, err := TryTaskLease(root, task, testLeaseOwner())
	if err != nil {
		t.Fatal(err)
	}
	if err := MoveTaskDir(root, task, StateDone); err != nil {
		t.Fatal(err)
	}
	done, _ := mustCurrentTask(t, root, task.ID)
	if err := FinalizeQueuedCompletion(QueuedTask{Root: root, Item: done}); err != nil {
		t.Fatal(err)
	}
	if err := lease.MarkCompleted(done.Dir); err != nil {
		t.Fatal(err)
	}
	// Simulate process death after the receipt is durable but before generation consumption and
	// ordinary lease cleanup: release the kernel descriptors while retaining crash metadata.
	lease.Quiesce()
	if err := unlockLeaseFile(lease.authority); err != nil {
		t.Fatal(err)
	}
	lease.authority = nil

	if err := ReconcileInterruptedCompletions([]string{root}); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := ReadAuditReopenRecord(root, task.ID); err != nil || ok {
		t.Fatalf("crash replay retained accepted generation: ok=%v err=%v", ok, err)
	}
	if !pathExists(done.Dir) {
		t.Fatal("crash replay restored an accepted audit completion")
	}
}

func TestTrustedManualCompletionConsumesAuditReopenGeneration(t *testing.T) {
	repo, git := gitRepo(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	git("commit", "-q", "--allow-empty", "-m", "manual implementation\n\nCoop-Task: manual")
	root := filepath.Join(repo, TasksRoot)
	task := taskWithCompletedChecklist(t, root, StateInProgress, "manual")
	record, err := CaptureAuditReopen(repo, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteAuditReopenRecord(root, record); err != nil {
		t.Fatal(err)
	}
	if err := CompleteTrustedTask(repo, root, task); err != nil {
		t.Fatal(err)
	}
	done, _ := mustCurrentTask(t, root, task.ID)
	receipt, ok := taskCompletionReceipt(root, done)
	if !ok || receipt.AuditReopenGeneration != record.Generation {
		t.Fatalf("manual completion receipt = %#v, ok=%v", receipt, ok)
	}
	if _, ok, err := ReadAuditReopenRecord(root, task.ID); err != nil || ok {
		t.Fatalf("manual completion retained generation: ok=%v err=%v", ok, err)
	}
}

// TestTaskOwnerRecordRoundTripsMismatchAndCorruption covers the owner record's registry I/O in
// isolation from any CLI verb: a clean round trip, a record whose TaskID doesn't match the id being
// read (mirroring the audit-reopen record's own id-binding check), and a corrupt body — both of the
// latter two must fail closed (an error), never silently read back as "no owner".
func TestTaskOwnerRecordRoundTripsMismatchAndCorruption(t *testing.T) {
	t.Run("round trip", func(t *testing.T) {
		root := t.TempDir()
		item := taskForLease(t, root, StateInProgress, "round-trip")
		instance, err := EnsureTaskInstance(root, item)
		if err != nil {
			t.Fatal(err)
		}
		want := humanOwnerRecordForTest("round-trip")
		want.Task = &instance
		want.ClaimedAt = want.ClaimedAt.Truncate(time.Second)
		if err := writeTaskOwnerRecord(root, want); err != nil {
			t.Fatal(err)
		}
		got, ok, err := ReadTaskOwnerRecord(root, "round-trip")
		if err != nil || !ok || !got.ClaimedAt.Equal(want.ClaimedAt) ||
			got.Version != want.Version || got.TaskID != want.TaskID || got.Source != want.Source ||
			got.User != want.User || got.Host != want.Host {
			t.Fatalf("round trip = %#v, ok=%v err=%v, want %#v", got, ok, err, want)
		}
		if err := removeTaskOwnerRecord(root, "round-trip"); err != nil {
			t.Fatal(err)
		}
		if _, ok, err := ReadTaskOwnerRecord(root, "round-trip"); err != nil || ok {
			t.Fatalf("after remove: ok=%v err=%v, want absent", ok, err)
		}
		// Removing an already-absent record is a no-op, not an error — most lifecycle transitions
		// (block/unblock/done on a loop-owned task) legitimately have none to clear.
		if err := removeTaskOwnerRecord(root, "round-trip"); err != nil {
			t.Fatalf("idempotent remove: %v", err)
		}
	})

	t.Run("missing record reads as absent, not an error", func(t *testing.T) {
		root := t.TempDir()
		if _, ok, err := ReadTaskOwnerRecord(root, "never-claimed"); err != nil || ok {
			t.Fatalf("never-written record = ok=%v err=%v, want (false, nil)", ok, err)
		}
	})

	t.Run("mismatched task id is rejected, not silently absent", func(t *testing.T) {
		root := t.TempDir()
		item := taskForLease(t, root, StateInProgress, "task-a")
		instance, err := EnsureTaskInstance(root, item)
		if err != nil {
			t.Fatal(err)
		}
		record := humanOwnerRecordForTest("task-a")
		record.Task = &instance
		if err := writeTaskOwnerRecord(root, record); err != nil {
			t.Fatal(err)
		}
		// Write task-a's already-validated bytes directly under task-b's registry name — provider-
		// writable task prose must never be able to redirect a claim onto a different task's record
		// (same threat TestTaskLeaseAuditReopenAuthorityIsScopedConsumedAndNotReusable covers for
		// audit-reopen authority).
		name, err := taskOwnerRecordName(root, "task-b")
		if err != nil {
			t.Fatal(err)
		}
		registry, err := OpenLeaseAuthorityRoot()
		if err != nil {
			t.Fatal(err)
		}
		data, _ := json.Marshal(record)
		if err := AtomicWriteTaskFile(registry, name, append(data, '\n')); err != nil {
			t.Fatal(err)
		}
		_ = registry.Close()
		if _, ok, err := ReadTaskOwnerRecord(root, "task-b"); err == nil || ok {
			t.Fatalf("mismatched-id record = ok=%v err=%v, want a validation error", ok, err)
		}
	})

	t.Run("corrupt body fails closed", func(t *testing.T) {
		root := t.TempDir()
		name, err := taskOwnerRecordName(root, "corrupt")
		if err != nil {
			t.Fatal(err)
		}
		registry, err := OpenLeaseAuthorityRoot()
		if err != nil {
			t.Fatal(err)
		}
		if err := AtomicWriteTaskFile(registry, name, []byte("not json\n")); err != nil {
			t.Fatal(err)
		}
		_ = registry.Close()
		if _, ok, err := ReadTaskOwnerRecord(root, "corrupt"); err == nil || ok {
			t.Fatalf("corrupt record = ok=%v err=%v, want an error", ok, err)
		}
	})

	t.Run("write validates before touching disk", func(t *testing.T) {
		root := t.TempDir()
		bad := TaskOwnerRecord{Version: taskOwnershipRecordVersion, TaskID: "bad", Kind: TaskOwnerHuman} // no task/source/user/host/time
		if err := writeTaskOwnerRecord(root, bad); err == nil {
			t.Fatal("write accepted an incomplete owner record")
		}
		if _, ok, err := ReadTaskOwnerRecord(root, "bad"); err != nil || ok {
			t.Fatalf("rejected write still landed: ok=%v err=%v", ok, err)
		}
	})
}

func TestTaskLeaseWritesHostHeartbeatAndReleases(t *testing.T) {
	root, id := t.TempDir(), "resume-me"
	item := taskForLease(t, root, StateInProgress, id)
	now := time.Date(2026, 7, 14, 12, 0, 0, 0, time.UTC)
	owner := testLeaseOwner()
	owner.Now = func() time.Time { return now }
	lease, _, err := TryTaskLease(root, item, owner)
	if err != nil {
		t.Fatal(err)
	}

	meta, ok := readLeaseAuthorityMetadata(root, id)
	if !ok || meta.RunID != owner.RunID || meta.ControllerPID != owner.PID || meta.Provider != owner.Provider || meta.Target != owner.Target {
		t.Fatalf("lease metadata = %+v, ok=%v", meta, ok)
	}
	if !meta.AcquiredAt.Equal(now) || !meta.HeartbeatAt.Equal(now) {
		t.Fatalf("initial metadata timestamps = %+v, want %s", meta, now)
	}

	now = now.Add(10 * time.Second)
	if err := MoveTaskDir(root, item, StateBlocked); err != nil {
		t.Fatal(err)
	}
	if err := lease.refresh(); err != nil {
		t.Fatal(err)
	}
	if got, ok := readLeaseAuthorityMetadata(root, id); !ok || !got.HeartbeatAt.Equal(now) {
		t.Fatalf("host heartbeat after task rename = %+v, ok=%v", got, ok)
	}
	for _, name := range []string{"lease.lock", "lease.json"} {
		if pathExists(filepath.Join(item.Dir, "tmp", name)) ||
			pathExists(filepath.Join(root, StateBlocked, id, "tmp", name)) {
			t.Fatalf("task-local lease mirror %s was created", name)
		}
	}
	doneItem, ok := mustCurrentTask(t, root, id)
	if !ok {
		t.Fatal("moved task disappeared before completion")
	}
	if err := MoveTaskDir(root, doneItem, StateDone); err != nil {
		t.Fatal(err)
	}
	if err := lease.Release(); err != nil {
		t.Fatal(err)
	}
	if _, ok := readLeaseAuthorityMetadata(root, id); ok {
		t.Fatal("normal release left host lease metadata behind")
	}
}

func TestTaskLeaseHeartbeatTickerRefreshesMetadata(t *testing.T) {
	root, id := t.TempDir(), "heartbeat"
	item := taskForLease(t, root, StateInProgress, id)
	now := time.Date(2026, 7, 14, 12, 0, 0, 0, time.UTC)
	ticks := make(chan time.Time, 1)
	owner := testLeaseOwner()
	owner.Now = func() time.Time { return now }
	owner.Ticker = func(interval time.Duration) (<-chan time.Time, func()) {
		if interval != leaseHeartbeatInterval {
			t.Fatalf("heartbeat interval = %s, want %s", interval, leaseHeartbeatInterval)
		}
		return ticks, func() {}
	}
	lease, _, err := TryTaskLease(root, item, owner)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lease.Release() })

	now = now.Add(leaseHeartbeatInterval)
	ticks <- now
	deadline := time.Now().Add(time.Second)
	for {
		meta, ok := readLeaseAuthorityMetadata(root, id)
		if ok && meta.HeartbeatAt.Equal(now) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("heartbeat metadata was not refreshed to %s", now)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestTaskLeaseQuiesceStopsHeartbeatAndRetainsLock(t *testing.T) {
	root, id := t.TempDir(), "quiesced"
	item := taskForLease(t, root, StateInProgress, id)
	ticks := make(chan time.Time, 1)
	owner := testLeaseOwner()
	owner.Ticker = func(time.Duration) (<-chan time.Time, func()) { return ticks, func() {} }
	lease, _, err := TryTaskLease(root, item, owner)
	if err != nil {
		t.Fatal(err)
	}
	lease.Quiesce()
	before, ok := readLeaseAuthorityMetadata(root, id)
	if !ok {
		t.Fatal("quiesced lease lost host metadata")
	}
	if got := observeTaskLease(item, owner.now()); got.State == leaseUnleased {
		t.Fatal("quiesce released the authoritative task lock")
	}
	ticks <- owner.now().Add(leaseHeartbeatInterval)
	if after, ok := readLeaseAuthorityMetadata(root, id); !ok || !after.HeartbeatAt.Equal(before.HeartbeatAt) {
		t.Fatalf("quiesced heartbeat changed metadata: before=%+v after=%+v ok=%v", before, after, ok)
	}
	if err := lease.Release(); err != nil {
		t.Fatal(err)
	}
}

func TestTaskLeaseIgnoresProviderControlledTmp(t *testing.T) {
	root, id := t.TempDir(), "provider-tmp"
	item := taskForLease(t, root, StateInProgress, id)
	tmp := filepath.Join(item.Dir, "tmp")
	if err := os.MkdirAll(tmp, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"lease.lock", "lease.json"} {
		if err := os.WriteFile(filepath.Join(tmp, name), []byte("provider-controlled\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	lease, _, err := TryTaskLease(root, item, testLeaseOwner())
	if err != nil {
		t.Fatal(err)
	}
	second, observed, err := TryTaskLease(root, item, TaskLeaseOwner{
		RunID: "second", PID: 4343, Provider: "claude", Target: "claude:test",
	})
	if err != nil || second != nil || observed.State == leaseUnleased {
		t.Fatalf("provider-local files affected host contention: lease=%v observed=%+v err=%v", second, observed, err)
	}
	if err := lease.Release(); err != nil {
		t.Fatal(err)
	}
	if got := observeTaskLease(item, testLeaseOwner().now()); got.State != leaseUnleased {
		t.Fatalf("provider-local files made released task look leased: %+v", got)
	}
	third, observed, err := TryTaskLease(root, item, TaskLeaseOwner{
		RunID: "third", PID: 4545, Provider: "gemini", Target: "gemini:test",
	})
	if err != nil || third == nil || observed.State != leaseUnleased {
		t.Fatalf("provider-local files blocked host reacquisition: lease=%v observed=%+v err=%v", third, observed, err)
	}
	if err := third.Release(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"lease.lock", "lease.json"} {
		data, readErr := os.ReadFile(filepath.Join(tmp, name))
		if readErr != nil || string(data) != "provider-controlled\n" {
			t.Fatalf("provider-local file %s changed to %q, err=%v", name, data, readErr)
		}
	}
}

func TestTaskLeaseObservationUsesLockNotHeartbeat(t *testing.T) {
	root, id := t.TempDir(), "locked"
	item := taskForLease(t, root, StateInProgress, id)
	now := time.Date(2026, 7, 14, 12, 1, 0, 0, time.UTC)
	owner := testLeaseOwner()
	owner.Now = func() time.Time { return now }
	lease, _, err := TryTaskLease(root, item, owner)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lease.Release() })

	if got := observeTaskLease(item, now); got.State != leaseBusy || got.Provider != "codex" {
		t.Errorf("fresh held lease = %+v, want busy codex", got)
	}
	lease.meta.HeartbeatAt = now.Add(-leaseStaleAfter - time.Second)
	if err := writeLeaseAuthorityMetadata(root, id, lease.meta); err != nil {
		t.Fatal(err)
	}
	if got := observeTaskLease(item, now); got.State != leaseStalled || got.Provider != "codex" {
		t.Errorf("stale held lease = %+v, want stalled codex", got)
	}
	if err := lease.Release(); err != nil {
		t.Fatal(err)
	}
	if got := observeTaskLease(item, now); got.State != leaseUnleased {
		t.Errorf("released lease = %+v, want unleased", got)
	}
}

func TestTaskLeaseAdoptionIgnoresMetadataPIDWhenLockIsFree(t *testing.T) {
	root, id := t.TempDir(), "pid-reused"
	taskForLease(t, root, StateInProgress, id)
	now := time.Now()
	stale := taskLeaseMetadata{
		Version:       leaseMetadataVersion,
		RunID:         "dead-run",
		ControllerPID: os.Getpid(), // deliberately live: PID metadata is never authority
		Provider:      "codex",
		Target:        "codex:old",
		AcquiredAt:    now.Add(-time.Hour),
		HeartbeatAt:   now.Add(-time.Hour),
	}
	authority, err := OpenLeaseAuthority(root, id, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := authority.Close(); err != nil {
		t.Fatal(err)
	}
	if err := writeLeaseAuthorityMetadata(root, id, stale); err != nil {
		t.Fatal(err)
	}

	owner := testLeaseOwner()
	owner.RunID = "new-run"
	owner.Now = time.Now
	assignment, err := assignLoopTask([]string{root}, owner)
	if err != nil || assignment.Outcome != assignmentReady || assignment.Task.Item.ID != id {
		t.Fatalf("PID-reuse adoption = %+v, err=%v", assignment, err)
	}
	if err := assignment.Lease.Release(); err != nil {
		t.Fatal(err)
	}
}

func TestAssignLoopTaskSkipsForeignLeaseAndFallsBackToTodo(t *testing.T) {
	root := t.TempDir()
	busy := taskForLease(t, root, StateInProgress, "a-busy")
	taskForLease(t, root, StateTodo, "b-todo")
	foreign, _, err := TryTaskLease(root, busy, testLeaseOwner())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = foreign.Release() })

	owner := testLeaseOwner()
	owner.RunID = "other-run"
	assignment, err := assignLoopTask([]string{root}, owner)
	if err != nil {
		t.Fatal(err)
	}
	if assignment.Outcome != assignmentReady || assignment.Task.Item.ID != "b-todo" || assignment.Counts.Todo != 0 || assignment.Counts.Doing != 2 {
		t.Fatalf("assignment = %+v, want todo fallback", assignment)
	}
	if assignment.Busy.Busy != 1 || assignment.Busy.Stalled != 0 {
		t.Errorf("busy summary = %+v, want one busy", assignment.Busy)
	}
	if err := assignment.Lease.Release(); err != nil {
		t.Fatal(err)
	}

	onlyBusy := t.TempDir()
	item := taskForLease(t, onlyBusy, StateInProgress, "busy")
	foreignOnly, _, err := TryTaskLease(onlyBusy, item, testLeaseOwner())
	if err != nil {
		t.Fatal(err)
	}
	defer foreignOnly.Release()
	assignment, err = assignLoopTask([]string{onlyBusy}, owner)
	if err != nil || assignment.Outcome != AssignmentUnavailable || assignment.Busy.Busy != 1 {
		t.Fatalf("all-foreign assignment = %+v, err=%v", assignment, err)
	}
}

// TestTaskLeaseProcess is a helper process for the race tests below. Keeping the lock in a second
// process verifies kernel flock semantics rather than relying on Go's same-process descriptor rules.
func TestTaskLeaseProcess(t *testing.T) {
	mode := os.Getenv("COOP_LEASE_HELPER")
	if mode == "" {
		return
	}
	root := os.Getenv("COOP_LEASE_ROOT")
	if gate := os.Getenv("COOP_LEASE_GATE"); gate != "" {
		for {
			if _, err := os.Stat(gate); err == nil {
				break
			}
			time.Sleep(time.Millisecond)
		}
	}
	owner := testLeaseOwner()
	owner.RunID, owner.PID = "helper-"+fmt.Sprint(os.Getpid()), os.Getpid()
	if mode == "stale" {
		owner.Now = func() time.Time { return time.Now().Add(-leaseStaleAfter - time.Second) }
	}
	assignment, err := assignLoopTask([]string{root}, owner)
	if err != nil {
		fmt.Printf("ERROR %v\n", err)
		return
	}
	switch assignment.Outcome {
	case assignmentReady:
		fmt.Printf("READY %s\n", assignment.Task.Item.ID)
		_, _ = io.Copy(io.Discard, os.Stdin)
		_ = assignment.Lease.Release()
	case AssignmentUnavailable:
		fmt.Println("UNAVAILABLE")
	default:
		fmt.Println("DRAINED")
	}
}

type leaseProcess struct {
	*taskHelperProcess
}

func startLeaseProcess(t *testing.T, root, mode, gate string) *leaseProcess {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestTaskLeaseProcess$")
	cmd.Env = append(os.Environ(),
		"COOP_LEASE_HELPER="+mode,
		"COOP_LEASE_ROOT="+root,
		"COOP_LEASE_GATE="+gate,
	)
	return &leaseProcess{startTaskHelperProcess(t, cmd)}
}

func (p *leaseProcess) result(t *testing.T) string {
	t.Helper()
	return p.line(t, "lease")
}

func (p *leaseProcess) release(t *testing.T) {
	t.Helper()
	_ = p.stdin.Close()
	if err := p.wait(t); err != nil {
		t.Fatal(err)
	}
}

func TestTaskLeaseProcessRaces(t *testing.T) {
	runRace := func(t *testing.T, state string) {
		root, id := t.TempDir(), "only-task"
		taskForLease(t, root, state, id)
		gate := filepath.Join(root, "start")
		first := startLeaseProcess(t, root, "assign", gate)
		second := startLeaseProcess(t, root, "assign", gate)
		if err := os.WriteFile(gate, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		one, two := first.result(t), second.result(t)
		if got := []string{one, two}; !(strings.HasPrefix(got[0], "READY ") && got[1] == "UNAVAILABLE") && !(strings.HasPrefix(got[1], "READY ") && got[0] == "UNAVAILABLE") {
			t.Fatalf("simultaneous %s claim = %v, want one ready and one unavailable", state, got)
		}
		if state == StateTodo && pathExists(filepath.Join(root, StateTodo, id)) {
			t.Fatal("losing todo contender recreated the task's old state path")
		}
		items := mustReadTaskTree(t, root)
		if len(items) != 1 || items[0].ID != id || items[0].State != StateInProgress {
			t.Fatalf("simultaneous %s claim left queue %+v, want one in-progress task", state, items)
		}
		first.release(t)
		second.release(t)
	}
	t.Run("simultaneous todo claim", func(t *testing.T) { runRace(t, StateTodo) })
	t.Run("simultaneous in-progress adoption", func(t *testing.T) { runRace(t, StateInProgress) })

	t.Run("dead owner is adopted immediately", func(t *testing.T) {
		root, id := t.TempDir(), "recover"
		taskForLease(t, root, StateInProgress, id)
		owner := startLeaseProcess(t, root, "assign", "")
		if got := owner.result(t); got != "READY "+id {
			t.Fatalf("owner = %q", got)
		}
		if err := owner.cmd.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		_ = owner.wait(t)
		adopter := testLeaseOwner()
		adopter.Now = time.Now
		assignment, err := assignLoopTask([]string{root}, adopter)
		if err != nil || assignment.Outcome != assignmentReady || assignment.Task.Item.ID != id {
			t.Fatalf("immediate adoption = %+v, err=%v", assignment, err)
		}
		if err := assignment.Lease.Release(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("stale heartbeat with a live lock stays stalled", func(t *testing.T) {
		root, id := t.TempDir(), "stalled"
		item := taskForLease(t, root, StateInProgress, id)
		holder := startLeaseProcess(t, root, "stale", "")
		if got := holder.result(t); got != "READY "+id {
			t.Fatalf("holder = %q", got)
		}
		if got := observeTaskLease(item, time.Now()); got.State != leaseStalled {
			t.Fatalf("live stale lease = %+v, want stalled", got)
		}
		owner := testLeaseOwner()
		owner.Now = time.Now
		assignment, err := assignLoopTask([]string{root}, owner)
		if err != nil || assignment.Outcome != AssignmentUnavailable || assignment.Busy.Stalled != 1 {
			t.Fatalf("stalled lock assignment = %+v, err=%v", assignment, err)
		}
		holder.release(t)
	})

	t.Run("two tasks let two controllers win", func(t *testing.T) {
		root := t.TempDir()
		taskForLease(t, root, StateTodo, "a")
		taskForLease(t, root, StateTodo, "b")
		gate := filepath.Join(root, "start")
		first := startLeaseProcess(t, root, "assign", gate)
		second := startLeaseProcess(t, root, "assign", gate)
		if err := os.WriteFile(gate, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		one, two := first.result(t), second.result(t)
		if (one != "READY a" || two != "READY b") && (one != "READY b" || two != "READY a") {
			t.Fatalf("two-task race = %q, %q; want a and b", one, two)
		}
		first.release(t)
		second.release(t)
	})
}

// The authority registry is durable trust state, so its location is part of the contract: pin the
// resolved path against the session store's state root rather than re-deriving it at review time.
func TestLeaseAuthorityRootIsDurableState(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir, err := durableLeaseAuthorityRoot()
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(home, ".local", "state", "coop", "task-leases", LeaseAuthorityVersion)
	if dir != want {
		t.Fatalf("authority root = %q, want %q", dir, want)
	}
	sessions, err := defaultSessionStateRootForTest()
	if err != nil {
		t.Fatal(err)
	}
	if got, session := filepath.Dir(filepath.Dir(dir)), filepath.Dir(sessions); got != session {
		t.Fatalf("authority state family = %q, session store uses %q", got, session)
	}
}

// A test binary that forgot to name its own registry must fail, never fall back to the developer's
// real one under HOME: that fallback let one package's tests leave 120,000 records there.
func TestLeaseAuthorityRootRefusesATestBinaryWithoutItsOwnRoot(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv(TestLeaseAuthorityRootEnv, "")
	if dir, err := leaseAuthorityRoot(); err == nil || !strings.Contains(err.Error(), TestLeaseAuthorityRootEnv) {
		t.Fatalf("leaseAuthorityRoot = %q, %v; want a refusal naming %s", dir, err, TestLeaseAuthorityRootEnv)
	}
	if _, err := OpenLeaseAuthorityRoot(); err == nil {
		t.Fatal("OpenLeaseAuthorityRoot opened a registry without the test root")
	}
}

func TestLeaseAuthorityRootCreatesOwnerOnlyRealDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state", "task-leases", LeaseAuthorityVersion)
	t.Setenv(TestLeaseAuthorityRootEnv, dir)
	registry, err := OpenLeaseAuthorityRoot()
	if err != nil {
		t.Fatal(err)
	}
	if err := registry.Close(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != 0o700 {
		t.Fatalf("fresh authority mode = %v, want a real 0700 directory", info.Mode())
	}
}

func TestLeaseAuthorityRootRejectsAFile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "authority")
	if err := os.WriteFile(dir, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(TestLeaseAuthorityRootEnv, dir)
	registry, err := OpenLeaseAuthorityRoot()
	if registry != nil || err == nil {
		t.Fatalf("open file authority path = (%v, %v), want refusal", registry, err)
	}
}

// A registry that cannot be opened names itself: the OS error alone reads as a stray mkdir.
func TestLeaseAuthorityOpenErrorNamesTheRegistry(t *testing.T) {
	root := filepath.Join(t.TempDir(), TasksRoot)
	writeTaskFile(t, filepath.Join(root, StateDone, "shipped", "task.md"), "# Shipped\n")
	items, err := ReadTaskTree(root)
	if err != nil {
		t.Fatal(err)
	}
	locked := t.TempDir()
	if err := os.Chmod(locked, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
	if os.Mkdir(filepath.Join(locked, "probe"), 0o700) == nil {
		t.Skip("this user can write a read-only folder")
	}
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		dir  string
		want error
	}{
		"cannot be created": {filepath.Join(locked, LeaseAuthorityVersion), fs.ErrPermission},
		"is a file":         {file, syscall.ENOTDIR},
	} {
		t.Setenv(TestLeaseAuthorityRootEnv, tc.dir)
		_, err := completionFingerprints(root, items)
		if !errors.Is(err, tc.want) || !strings.Contains(err.Error(), "open the task lease registry "+tc.dir) {
			t.Errorf("%s: %v; want the registry named and %v kept", name, err, tc.want)
		}
	}
}

func TestLeaseAuthorityConcurrentFreshOpensConverge(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "state", "task-leases", LeaseAuthorityVersion)
	t.Setenv(TestLeaseAuthorityRootEnv, dir)
	const openers = 8
	errs := make([]error, openers)
	var wg sync.WaitGroup
	for i := range openers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			registry, err := OpenLeaseAuthorityRoot()
			if err == nil {
				err = registry.Close()
			}
			errs[i] = err
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("opener %d = %v", i, err)
		}
	}
	if !pathExists(dir) {
		t.Fatalf("concurrent opens did not create %s", dir)
	}
}

// A board refresh holds the lease lock shared for an instant. A session claim or a pending-review
// step that meets that probe still takes the lock; only a real lease refuses, and promptly.
func TestAnObserverProbeDoesNotLookLikeALeaseToAnExclusiveLocker(t *testing.T) {
	root := t.TempDir()
	probeFor := func(id string) {
		t.Helper()
		probe, err := lockLeaseAuthority(root, id, true, syscall.LOCK_SH|syscall.LOCK_NB)
		if err != nil {
			t.Fatal(err)
		}
		go func() { time.Sleep(5 * time.Millisecond); _ = unlockLeaseFile(probe) }()
	}

	claimed := taskForLease(t, root, StateTodo, "claimed")
	probeFor(claimed.ID)
	if _, err := ClaimSessionTask(root, claimed, selfActor(t, "claude")); err != nil {
		t.Fatalf("session claim during a board probe = %v, want it claimed", err)
	}
	reviewed := taskForLease(t, root, StateDone, "reviewed")
	probeFor(reviewed.ID)
	authority, err := lockLeaseAuthorityExclusive(root, reviewed.ID, false)
	if err != nil {
		t.Fatalf("pending-review lock during a board probe = %v, want it held", err)
	}
	if err := unlockLeaseFile(authority); err != nil {
		t.Fatal(err)
	}

	leased := taskForLease(t, root, StateInProgress, "leased")
	lease, _, err := TryTaskLease(root, leased, testLeaseOwner())
	if err != nil || lease == nil {
		t.Fatalf("fixture lease: %v", err)
	}
	defer lease.Release()
	started := time.Now()
	if _, err := ClaimSessionTask(root, leased, selfActor(t, "claude")); !errors.Is(err, ErrTaskLeased) {
		t.Fatalf("session claim of a leased task = %v, want %v", err, ErrTaskLeased)
	}
	if _, err := lockLeaseAuthorityExclusive(root, leased.ID, false); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("pending-review lock of a leased task = %v, want it busy", err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("refusing a real lease took %v, want a bounded wait", elapsed)
	}
}

// A read-only observer must not look like a lease to another observer: while one probe (or a
// completion scan's receipt read) holds the lock shared, a second probe still sees the task unleased.
func TestLeaseObserversDoNotSeeEachOtherAsALease(t *testing.T) {
	root := t.TempDir()
	task := taskForLease(t, root, StateInProgress, "observed-twice")
	probe, err := lockLeaseAuthority(root, task.ID, true, syscall.LOCK_SH|syscall.LOCK_NB)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unlockLeaseFile(probe) }()
	if got := observeLeaseAt(root, task.ID, time.Now()); got.State != leaseUnleased {
		t.Fatalf("observation during another probe = %+v, want unleased", got)
	}
}

// A queue deleted by hand keeps the key of its records, so the fork that holds one of its tasks can
// still end that assignment; a name that exists but does not resolve, a dangling link, is refused.
func TestLeaseAuthorityKeyOfAGoneQueue(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "project", ".agent", "tasks")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	before, err := LeaseAuthorityKey(root, "task")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(base, "project")); err != nil {
		t.Fatal(err)
	}
	if after, err := LeaseAuthorityKey(root, "task"); err != nil || after != before {
		t.Fatalf("key of the gone queue = %q, %v; want %q", after, err, before)
	}
	if err := os.Symlink(filepath.Join(base, "nowhere"), filepath.Join(base, "project")); err != nil {
		t.Fatal(err)
	}
	if key, err := LeaseAuthorityKey(root, "task"); err == nil {
		t.Fatalf("key through a dangling link = %q; want an error", key)
	}
}
