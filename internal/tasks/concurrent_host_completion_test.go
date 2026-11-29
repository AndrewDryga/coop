package tasks

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/AndrewDryga/coop/internal/forkspace"
)

func TestConcurrentHostCompletions(t *testing.T) {
	t.Setenv(TestLeaseAuthorityRootEnv, t.TempDir())
	for _, tc := range []struct {
		name string
		want []string
	}{
		{name: "host close records its unique bound commit", want: []string{"host-task"}},
		{name: "box close receipt is not host proof"},
		{name: "manual move without receipt"},
		{name: "legacy receipt has no host proof"},
		{name: "host archive predates the window"},
		{name: "host commit rewritten after close"},
		{name: "extra bound commit after close"},
		{name: "unreadable current head"},
		{name: "duplicate candidate IDs across queues"},
		{name: "pending review receipt keeps host proof", want: []string{"host-task"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := initRepo(t)
			root := filepath.Join(repo, TasksRoot)
			task := taskWithCompletedChecklist(t, root, StateInProgress, "host-task")
			var otherRoot string
			var other Item
			roots := []string{root}
			if tc.name == "duplicate candidate IDs across queues" {
				otherRoot = t.TempDir()
				other = taskWithCompletedChecklist(t, otherRoot, StateInProgress, task.ID)
				roots = append(roots, otherRoot)
			}

			var binding string
			if tc.name == "host archive predates the window" {
				binding = commitConcurrentHostTask(t, repo, task.ID)
				if err := CompleteTrustedTask(repo, root, task); err != nil {
					t.Fatalf("complete before window: %v", err)
				}
				receipt, ok := taskCompletionReceipt(root, mustCurrentTaskValue(t, root, task.ID))
				if !ok || receipt.HostCommit != binding {
					t.Fatalf("host completion receipt = %+v, ok %v; want host commit %s", receipt, ok, binding)
				}
			} else if tc.name == "pending review receipt keeps host proof" {
				subject := taskWithCompletedChecklist(t, root, StateInProgress, "review-subject")
				if err := CompleteTrustedTask(repo, root, subject); err != nil {
					t.Fatalf("complete review subject: %v", err)
				}
				base := forkspace.GitOut(repo, "rev-parse", "HEAD")
				plan := pendingReviewTestPlan(t, repo, root, base)
				reviewWindows, err := BeginReviewCompletionWindowsWithPending([]string{root}, []string{subject.ID}, plan)
				if err != nil {
					t.Fatalf("begin pending review window: %v", err)
				}
				t.Cleanup(func() {
					if err := reviewWindows.Close(); err != nil {
						t.Error(err)
					}
				})
			}

			windows, err := BeginCompletionWindows(roots)
			if err != nil {
				t.Fatalf("begin completion window: %v", err)
			}
			t.Cleanup(func() {
				if err := windows.Close(); err != nil {
					t.Error(err)
				}
			})

			if tc.name != "host archive predates the window" {
				binding = commitConcurrentHostTask(t, repo, task.ID)
				if tc.name != "pending review receipt keeps host proof" {
					switch tc.name {
					case "host close records its unique bound commit":
						if err := CompleteTrustedTask(repo, root, task); err != nil {
							t.Fatalf("complete trusted task: %v", err)
						}
					case "box close receipt is not host proof":
						if _, err := CompleteBoxTask(repo, root, task, ClaimActor{}); err != nil {
							t.Fatalf("complete through box task tool: %v", err)
						}
					case "manual move without receipt", "legacy receipt has no host proof":
						if err := MoveTaskDir(root, task, StateDone); err != nil {
							t.Fatalf("move task to archive: %v", err)
						}
						done := mustCurrentTaskValue(t, root, task.ID)
						if err := FinalizeQueuedCompletion(QueuedTask{Root: root, Item: done}); err != nil {
							t.Fatalf("finalize manual archive: %v", err)
						}
						if tc.name == "legacy receipt has no host proof" {
							authority, err := lockLeaseAuthorityExclusive(root, task.ID, true)
							if err != nil {
								t.Fatalf("lock legacy receipt authority: %v", err)
							}
							if err := writeLeaseCompletionReceipt(authority, done.Dir); err != nil {
								t.Fatalf("write legacy receipt: %v", err)
							}
							if err := unlockLeaseFile(authority); err != nil {
								t.Fatalf("unlock legacy receipt authority: %v", err)
							}
						}
					case "host commit rewritten after close", "extra bound commit after close", "unreadable current head", "duplicate candidate IDs across queues":
						if err := CompleteTrustedTask(repo, root, task); err != nil {
							t.Fatalf("complete trusted task: %v", err)
						}
					default:
						t.Fatalf("unhandled test case %q", tc.name)
					}
				} else if err := CompleteTrustedTask(repo, root, task); err != nil {
					t.Fatalf("complete trusted task with active review: %v", err)
				}
			}

			done := mustCurrentTaskValue(t, root, task.ID)
			receipt, hasReceipt := taskCompletionReceipt(root, done)
			switch tc.name {
			case "host close records its unique bound commit", "host archive predates the window", "host commit rewritten after close", "extra bound commit after close", "unreadable current head", "duplicate candidate IDs across queues", "pending review receipt keeps host proof":
				if !hasReceipt || receipt.HostCommit != binding {
					t.Fatalf("completion receipt = %+v, ok %v; want full host commit %s", receipt, hasReceipt, binding)
				}
			case "manual move without receipt":
				if hasReceipt {
					t.Fatalf("manual move unexpectedly has a completion receipt: %+v", receipt)
				}
			}
			if tc.name == "box close receipt is not host proof" && (!hasReceipt || receipt.HostCommit != "") {
				t.Fatalf("box completion receipt = %+v, ok %v; want a receipt without host proof", receipt, hasReceipt)
			}
			if tc.name == "legacy receipt has no host proof" && (!hasReceipt || receipt.HostCommit != "") {
				t.Fatalf("legacy completion receipt = %+v, ok %v; want a receipt without host proof", receipt, hasReceipt)
			}
			if tc.name == "pending review receipt keeps host proof" {
				record, ok, err := readPendingReviewRecord(root, task.ID)
				if err != nil || !ok || record.Prepared || record.Fingerprint.Receipt != receipt.Nonce {
					t.Fatalf("pending review = %+v, %v, %v; want active debt matching the host receipt", record, ok, err)
				}
			}

			if tc.name == "host commit rewritten after close" {
				git(t, repo, "commit", "--amend", "--allow-empty", "-qm", "Rewritten host work\n\nCoop-Task: "+task.ID)
			}
			if tc.name == "extra bound commit after close" {
				git(t, repo, "commit", "--allow-empty", "-qm", "Extra host binding\n\nCoop-Task: "+task.ID)
			}
			if tc.name == "duplicate candidate IDs across queues" {
				if err := MoveTaskDir(otherRoot, other, StateDone); err != nil {
					t.Fatalf("move duplicate task to archive: %v", err)
				}
				otherDone := mustCurrentTaskValue(t, otherRoot, other.ID)
				if err := FinalizeQueuedCompletion(QueuedTask{Root: otherRoot, Item: otherDone}); err != nil {
					t.Fatalf("finalize duplicate archive: %v", err)
				}
			}

			candidates, err := windows.candidates()
			if err != nil {
				t.Fatalf("read completion candidates: %v", err)
			}
			if tc.name == "host archive predates the window" {
				candidates = []QueuedTask{{Root: root, Item: done}}
			}
			if tc.name == "duplicate candidate IDs across queues" && len(candidates) != 2 {
				t.Fatalf("completion candidates = %+v; want both duplicate ids", candidates)
			} else if tc.name != "duplicate candidate IDs across queues" && (len(candidates) != 1 || candidates[0].Item.ID != task.ID) {
				t.Fatalf("completion candidates = %+v; want the arrived host task", candidates)
			}
			head := forkspace.GitOut(repo, "rev-parse", "HEAD")
			if tc.name == "unreadable current head" {
				head = "not-a-commit"
			}
			if got := windows.ConcurrentHostCompletions(repo, head, candidates); !slices.Equal(got, tc.want) {
				t.Fatalf("ConcurrentHostCompletions = %v, want %v", got, tc.want)
			}
		})
	}
}

func commitConcurrentHostTask(t *testing.T, repo, id string) string {
	t.Helper()
	git(t, repo, "commit", "--allow-empty", "-qm", "Complete "+id+"\n\nCoop-Task: "+id)
	return forkspace.GitOut(repo, "rev-parse", "HEAD")
}

func mustCurrentTaskValue(t *testing.T, root, id string) Item {
	t.Helper()
	item, ok, err := CurrentTask(root, id)
	if err != nil || !ok {
		t.Fatalf("CurrentTask(%q, %q) = %+v, %v, %v", root, id, item, ok, err)
	}
	return item
}
