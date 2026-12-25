package loop

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/tasks"
)

func runWorkerGit(git func(...string), repo string, args ...string) {
	git(append([]string{"-C", repo, "-c", "user.name=Test", "-c", "user.email=test@example.org"}, args...)...)
}

func TestLocalWorkerCompletion(t *testing.T) {
	for _, kind := range []string{"ordinary", "approval", "decline", "changed", "empty", "no-change", "staged", "receipt", "lost-tree"} {
		t.Run(kind, func(t *testing.T) {
			repo, queue, git := pendingReviewRepoWithGit(t, "prior", "subject", 0)
			base := forkspace.GitOut(repo, "rev-parse", "HEAD")
			writeTaskFile(t, filepath.Join(queue, stateTodo, "subject", "state.md"), "# State — Subject\n\n**Status:** in progress\n**Done so far:** verified\n**Next action:** complete\n**Traps:** none\n")
			if err := tasks.RewriteSubtasks(filepath.Join(queue, stateTodo, "subject"), []tasks.Subtask{{Text: "work verified", Done: true}}); err != nil {
				t.Fatal(err)
			}
			if kind == "staged" {
				writeTaskFile(t, filepath.Join(repo, "owner"), "staged\n")
				git("add", "owner")
				writeTaskFile(t, filepath.Join(repo, "owner"), "editor\n")
			}
			calls := 0
			tip := base
			review := kind == "approval" || kind == "decline" || kind == "changed"
			run := func() (int, error) {
				c, _ := reviewOnlyControl(t, repo, "AUDIT EVIDENCE — subject — gate: checked — findings: none\nREVIEW COMPLETE — PASS — reopened: none")
				if kind == "receipt" && calls == 0 {
					c.beforeLocalReceipt = func() error { return io.ErrShortWrite }
				}
				if kind == "lost-tree" {
					tree := forkspace.GitOut(repo, "rev-parse", "HEAD^{tree}")
					object := filepath.Join(repo, ".git", "objects", tree[:2], tree[2:])
					c.beforeLocalReceipt = func() error {
						return os.Rename(object, object+".hidden")
					}
				}
				respond := c.boxRun
				c.boxRun = func(s box.RunSpec) (int, error) {
					if s.TaskTools == nil {
						return respond(s)
					}
					calls++
					if calls > 1 || s.Repo == repo || s.PolicyRepo != repo || s.ActivityTask == nil || s.ActivityTask.QueueID == "" || s.ActivityTask.TaskID == "" || s.AssignedTask != "subject" {
						t.Fatalf("invalid local attempt %q %q", s.Repo, s.PolicyRepo)
					}
					args := map[string]any{"id": "subject", "unrun_checks": []string{}}
					if kind == "no-change" {
						args["outcome"] = "already_satisfied"
						args["reason"] = "The existing base implementation meets the task."
						args["evidence"] = "The required checklist and focused inspection passed."
					} else {
						if kind != "empty" {
							writeTaskFile(t, filepath.Join(s.Repo, "source"), "implemented\n")
							git("-C", s.Repo, "add", "source")
						}
						if review {
							writeTaskFile(t, filepath.Join(s.Repo, ".claude/settings.json"), "{}\n")
							git("-C", s.Repo, "add", "-f", ".claude/settings.json")
						}
						commit := []string{"-C", s.Repo, "-c", "user.name=Test", "-c", "user.email=test@example.org", "commit", "--allow-empty", "-qm", "worker\n\nCoop-Task: subject"}
						if kind != "empty" {
							commit = append(commit, "--only", "--", "source")
						}
						if review {
							commit = append(commit, ".claude/settings.json")
						}
						git(commit...)
						tip = forkspace.GitOut(s.Repo, "rev-parse", "HEAD")
					}
					if forkspace.GitOut(repo, "rev-parse", "HEAD") != base {
						t.Fatal("early publication")
					}
					if refused, text := callTaskTool(t, s.TaskTools, "tasks_append_log", map[string]any{"id": "subject", "entry": "Implemented the change and checked the resulting commit."}); refused {
						t.Fatal(text)
					}
					if refused, text := callTaskTool(t, s.TaskTools, "tasks_complete", args); refused {
						t.Fatal(text)
					}
					_, err := io.WriteString(s.Stdout, workDone)
					return 0, err
				}
				return c.Run(RunSpec{Repo: repo, Image: "fixture", Agent: "claude", Queues: []string{tasksRoot}, Sink: io.Discard, Continue: "coop loop claude", Rotation: rts("work"), MaxTasks: 1})
			}
			if kind == "lost-tree" {
				output := captureStderr(t, func() {
					if code, err := run(); code != 1 || err == nil {
						t.Fatalf("accepted unreadable range %d %v", code, err)
					}
				})
				if !strings.Contains(output, "Could not list the files this task changed") || !strings.Contains(output, "Continue:") {
					t.Fatal(output)
				}
				return
			}
			code, err := run()
			if kind == "receipt" {
				if !errors.Is(err, io.ErrShortWrite) || tip == base || forkspace.GitOut(repo, "rev-parse", "HEAD") != tip {
					t.Fatalf("expected installed change without receipt, %d %v", code, err)
				}
				code, err = run()
			}
			if review {
				if !errors.Is(err, box.ErrLocalApproval) {
					t.Fatalf("expected approval, %d %v", code, err)
				}
				item, ok, errItem := tasks.CurrentTask(queue, "subject")
				if !ok || errItem != nil || item.State != tasks.StateInProgress {
					t.Fatalf("waiting task %q %v", item.State, errItem)
				}
				groups, e := box.ReviewApprovalGroups(nil, repo)
				if e != nil || len(groups) != 1 || !groups[0].LocalWorker() {
					t.Fatalf("groups %d %v", len(groups), e)
				}
				if kind == "decline" {
					_, e = groups[0].Dismiss(t.Context())
				} else {
					_, e = groups[0].Publish(t.Context())
				}
				if e != nil {
					t.Fatal(e)
				}
				if kind == "changed" {
					writeTaskFile(t, filepath.Join(item.Dir, "log.md"), "different")
				}
				if forkspace.GitOut(repo, "rev-parse", "HEAD") != base {
					t.Fatal("approval moved the branch")
				}
				code, err = run()
				if kind != "approval" {
					if err == nil || forkspace.GitOut(repo, "rev-parse", "HEAD") != base || kind == "decline" && !errors.Is(err, box.ErrLocalDeclined) {
						t.Fatalf("unexpected resume %d %v", code, err)
					}
					return
				}
			}
			if err != nil || code != 0 || calls != 1 {
				t.Fatalf("loop %d calls %d %v", code, calls, err)
			}
			if got := forkspace.GitOut(repo, "rev-parse", "HEAD"); got != tip {
				t.Fatalf("wrong head %q want %q", got, tip)
			}
			if kind == "staged" {
				body, err := os.ReadFile(filepath.Join(repo, "owner"))
				if err != nil || string(body) != "editor\n" || forkspace.GitOut(repo, "show", ":owner") != "staged" {
					t.Fatal("outside changes lost", err)
				}
			}
			if item, ok, e := tasks.CurrentTask(queue, "subject"); !ok || e != nil || item.State != tasks.StateDone {
				t.Fatalf("task %q %v", item.State, e)
			}
		})
	}
}
