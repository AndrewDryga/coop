package loop

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/ladder"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/taskmcp"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

func TestLoopCompletionMCPRepair(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	for _, scenario := range []string{"same session", "explicit no change", "no change over an older commit", "no change after refusal", "edit after no-change completion", "resume after exit", "unconfirmed commit", "failed move", "unfinished checklist", "never written", "two correction cap", "unsupported session", "abnormal exit"} {
		t.Run(scenario, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			repo, git := gitrepo.New(t)
			writeTaskFile(t, filepath.Join(repo, ".gitignore"), ".agent/\n")
			git("add", ".gitignore")
			git("commit", "-m", "base")
			base := forkspace.GitOut(repo, "rev-parse", "HEAD")
			id := "decision"
			if scenario == "no change over an older commit" {
				// Committed long ago, with other work on top: no new commit can bind it.
				git("commit", "--allow-empty", "-m", "Decide\n\nCoop-Task: "+id)
				git("commit", "--allow-empty", "-m", "later work")
			}
			start := forkspace.GitOut(repo, "rev-parse", "HEAD")
			if scenario == "edit after no-change completion" {
				writeTaskFile(t, filepath.Join(repo, "inherited.txt"), "inherited work\n")
			}
			writeTaskFile(t, filepath.Join(repo, tasksRoot, stateTodo, id, "task.md"), "# Decision\n- [x] required acceptance checks passed\n")
			writeTaskFile(t, filepath.Join(repo, tasksRoot, stateTodo, id, "state.md"), "# State — Decision\n\n**Status:** in progress\n**Done so far:** verified\n**Next action:** complete\n**Traps:** none\n")
			writeTaskFile(t, filepath.Join(repo, tasksRoot, stateTodo, id, "log.md"), "# Log — Decision\n\n- Verified the required acceptance checks.\n")
			if scenario == "unfinished checklist" {
				writeTaskFile(t, filepath.Join(repo, tasksRoot, stateTodo, id, "task.md"), "# Decision\n- [ ] required verification is still pending\n")
			}
			if scenario == "never written" {
				// The scaffold the host's `coop tasks done` closes as it stands. A worker never may:
				// it is refused until the task is written and its work is committed.
				writeTaskFile(t, filepath.Join(repo, tasksRoot, stateTodo, id, "task.md"), "# Decision\n\n## Subtasks\n\n- [ ] <a small step with a way to check it worked>\n")
				writeTaskFile(t, filepath.Join(repo, tasksRoot, stateTodo, id, "state.md"), "# State — Decision\n\n**Status:** not started\n**Done so far:** —\n**Next action:** <the next concrete step>\n**Traps:** <anything the next session needs to watch for, or —>\n")
			}
			cfg := openConfig(&config.Config{RepoOverride: repo, ConfigDir: t.TempDir(), Homes: true})
			rt := runtime.Runtime{Name: "true"}
			var checkCleanup func(string)
			if scenario == "explicit no change" || scenario == "abnormal exit" {
				rt, checkCleanup = recordLoopServiceCleanup(t, repo)
			}
			c := New(cfg, rt, "test", Host{})
			attempts := 0
			const sessionID = "018f6352-6281-7ae1-a1d5-07c3399de43d"
			c.boxRun = func(s box.RunSpec) (int, error) {
				attempts++
				if attempts > 5 || s.TaskTools == nil {
					t.Fatalf("unexpected attempt %d without usable task tools", attempts)
				}
				// The terminal corrections resume the same worker, and keep its task's base.
				if !slices.Contains(s.ExtraArgs, "COOP_REVIEW_BASE="+base) {
					t.Fatalf("attempt %d environment %v lacks the task's starting commit %s", attempts, s.ExtraArgs, base)
				}
				if scenario == "abnormal exit" {
					if strings.Contains(strings.Join(s.Cmd, "\n"), "TERMINAL TASK CORRECTION ONLY") {
						t.Fatal("abnormal provider exit entered terminal correction")
					}
					_, _ = io.WriteString(s.Stderr, "not logged in\n")
					_, _ = io.WriteString(s.Stdout, "{\"type\":\"result\",\"subtype\":\"error\",\"is_error\":true,\"num_turns\":1,\"session_id\":\""+sessionID+"\",\"result\":\"not logged in\"}\n")
					return 1, nil
				}
				if attempts > 1 {
					joined := strings.Join(s.Cmd, "\n")
					if !strings.Contains(joined, "--resume\n"+sessionID) || !strings.Contains(joined, "TERMINAL TASK CORRECTION ONLY") {
						t.Fatalf("correction did not resume exact session with bounded prompt: %q", s.Cmd)
					}
				}
				client, server := net.Pipe()
				ctx, cancel := context.WithCancel(context.Background())
				done := make(chan error, 1)
				go func() { done <- s.TaskTools.Serve(ctx, server) }()
				defer func() {
					cancel()
					client.Close()
					server.Close()
					<-done
				}()
				reader := bufio.NewReader(client)
				request := func(method string, params any) map[string]any {
					t.Helper()
					if err := client.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
						t.Fatal(err)
					}
					if err := json.NewEncoder(client).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params}); err != nil {
						t.Fatal(err)
					}
					line, err := reader.ReadBytes('\n')
					if err != nil {
						t.Fatal(err)
					}
					var reply map[string]any
					if err := json.Unmarshal(line, &reply); err != nil {
						t.Fatal(err)
					}
					result, ok := reply["result"].(map[string]any)
					if !ok {
						t.Fatalf("request %s failed: %s", method, line)
					}
					return result
				}
				request("initialize", map[string]any{"protocolVersion": "2024-11-05", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "test", "version": "0"}})
				noChange := scenario == "explicit no change" || scenario == "edit after no-change completion" || scenario == "no change over an older commit"
				complete := func() map[string]any {
					args := map[string]any{"id": id, "unrun_checks": []string{}}
					if noChange {
						args["outcome"] = "already_satisfied"
						args["reason"] = "The existing base implementation meets the task."
						args["evidence"] = "The required checklist and focused inspection passed."
					}
					return request("tools/call", map[string]any{"name": "tasks_complete", "arguments": args})
				}
				if attempts == 1 && scenario != "unfinished checklist" && !noChange {
					reply := complete()
					if reply["isError"] != true {
						t.Fatalf("no-commit completion accepted: %v", reply)
					}
					if text, _ := json.Marshal(reply); scenario == "never written" && !strings.Contains(string(text), "task checklist is unfinished") {
						t.Fatalf("a worker's close of a never-written task was not refused for its checklist: %s", text)
					}
					if current, ok, err := tasks.CurrentTask(filepath.Join(repo, tasksRoot), id); err != nil || !ok || current.State != tasks.StateInProgress {
						t.Fatalf("refusal changed task: %v, %v, %v", current, ok, err)
					}
				}
				if scenario == "two correction cap" || scenario == "unsupported session" {
					// Keep exiting normally without a terminal action. Coop must give up after two
					// exact-session corrections instead of starting a fresh worker forever.
				} else if noChange || scenario == "no change after refusal" {
					noChange = true
					if reply := complete(); reply["isError"] == true {
						t.Fatalf("explicit no-change completion refused: %v", reply)
					}
					if scenario == "edit after no-change completion" {
						status := forkspace.GitOut(repo, "status", "--porcelain", "--untracked-files=all")
						writeTaskFile(t, filepath.Join(repo, "inherited.txt"), "changed after completion\n")
						if got := forkspace.GitOut(repo, "status", "--porcelain", "--untracked-files=all"); got != status {
							t.Fatal("fixture must leave status labels unchanged")
						}
					}
				} else if scenario != "resume after exit" || attempts == 2 {
					if attempts == 1 || scenario == "resume after exit" {
						writeTaskFile(t, filepath.Join(s.Repo, "answer.txt"), "implemented\n")
						runWorkerGit(git, s.Repo, "add", "answer.txt")
						runWorkerGit(git, s.Repo, "commit", "-m", "Implement the contract\n\nCoop-Task: "+id)
					}
					if scenario == "failed move" {
						obstruction := filepath.Join(repo, tasksRoot, tasks.StateDone, id)
						if attempts == 1 {
							writeTaskFile(t, obstruction, "obstruct the folder move\n")
						} else if err := os.Remove(obstruction); err != nil {
							t.Fatal(err)
						}
					}
					if (scenario == "unfinished checklist" || scenario == "never written") && attempts == 2 {
						writeTaskFile(t, filepath.Join(repo, tasksRoot, stateInProgress, id, "task.md"), "# Decision\n- [x] required verification is complete\n")
					}
					if scenario == "never written" && attempts == 2 {
						writeTaskFile(t, filepath.Join(repo, tasksRoot, stateInProgress, id, "state.md"), "# State — Decision\n\n**Status:** in progress\n**Done so far:** verified\n**Next action:** complete\n**Traps:** none\n")
					}
					if scenario != "unconfirmed commit" || attempts == 2 {
						wantRefusal := attempts == 1 && (scenario == "failed move" || scenario == "unfinished checklist" || scenario == "never written")
						if reply := complete(); (reply["isError"] == true) != wantRefusal {
							t.Fatalf("repaired completion = %v in %s attempt %d", reply, scenario, attempts)
						}
					}
				}
				streamSession := sessionID
				if scenario == "unsupported session" {
					streamSession = ""
				}
				_, err := io.WriteString(s.Stdout, "{\"type\":\"result\",\"subtype\":\"success\",\"is_error\":false,\"num_turns\":1,\"session_id\":\""+streamSession+"\",\"result\":\"done\"}\n")
				return 0, err
			}
			var code int
			var err error
			output := captureStderr(t, func() {
				code, err = c.Run(RunSpec{Repo: repo, Image: "fixture", Agent: "claude", Queues: []string{tasksRoot}, Sink: io.Discard, MaxTasks: 1, Rotation: ladder.NewRotation([]agents.Target{target("claude", "test")})})
			})
			if checkCleanup != nil {
				checkCleanup(c.runID)
			}
			if scenario == "edit after no-change completion" {
				if code == 0 || err == nil || attempts != 1 {
					t.Fatalf("post-completion mutation accepted: %d, %v, %d attempts", code, err, attempts)
				}
				if current, ok, err := tasks.CurrentTask(filepath.Join(repo, tasksRoot), id); err != nil || !ok || current.State != tasks.StateInProgress {
					t.Fatalf("changed task was not restored: %v, %v, %v", current, ok, err)
				}
				body, readErr := os.ReadFile(filepath.Join(repo, "inherited.txt"))
				if readErr != nil || string(body) != "changed after completion\n" || forkspace.GitOut(repo, "rev-parse", "HEAD") != base {
					t.Fatalf("denial lost the user's work/history: %q, %v", body, readErr)
				}
				if strings.Contains(output, "Task completed:") || strings.Contains(output, "All tasks passed") {
					t.Fatalf("post-completion mutation claimed success: %s", output)
				}
				return
			}
			if scenario == "two correction cap" {
				if code != 1 || err == nil || attempts != 3 || !strings.Contains(err.Error(), "after 2 terminal corrections") {
					t.Fatalf("terminal correction cap = %d, %v, %d attempts", code, err, attempts)
				}
				if current, ok, err := tasks.CurrentTask(filepath.Join(repo, tasksRoot), id); err != nil || !ok || current.State != tasks.StateInProgress {
					t.Fatalf("capped task was not preserved: %v, %v, %v", current, ok, err)
				}
				for _, want := range []string{"Set aside Decision", "stays in the task's private checkout", "Task:", "coop tasks path " + id, "Continue:", "coop loop"} {
					if !strings.Contains(output, want) {
						t.Fatalf("capped stop omitted %q: %s", want, output)
					}
				}
				if strings.Contains(output, "Task completed:") || strings.Contains(output, "All tasks passed") {
					t.Fatalf("capped task claimed success: %s", output)
				}
			}
			if scenario == "unsupported session" {
				if code != 1 || err == nil || attempts != 1 || !strings.Contains(err.Error(), "cannot resume the exact worker session") {
					t.Fatalf("unsupported correction = %d, %v, %d attempts", code, err, attempts)
				}
			}
			if scenario == "two correction cap" || scenario == "unsupported session" {
				// The stop names why, and the worker's refused close, in the terminal and in log.md.
				cause := map[string]string{
					"two correction cap":  "Task decision remained in progress after 2 terminal corrections.",
					"unsupported session": "Cannot resume the exact worker session for terminal task correction.",
				}[scenario]
				refused := "The worker's last tasks_complete call was refused: complete decision: implementation completion needs a task-bound commit"
				if shown := strings.Join(strings.Fields(output), " "); !strings.Contains(shown, cause+" "+refused) {
					t.Fatalf("stop does not name its cause and the refused close %q: %s", cause+" "+refused, output)
				}
				log, err := os.ReadFile(filepath.Join(repo, tasksRoot, stateInProgress, id, "log.md"))
				if err != nil || !strings.Contains(string(log), "\n- loop set this task aside: The agent ended without a commit and without closing the task. "+cause+" "+refused) {
					t.Fatalf("log.md does not record the stop: %s, %v", log, err)
				}
				return
			}
			if scenario == "abnormal exit" {
				if code == 0 || err == nil || attempts < 1 || strings.Contains(output, "Returning its terminal validation error") {
					t.Fatalf("abnormal exit entered terminal correction: %d, %v, %d attempts\n%s", code, err, attempts, output)
				}
				return
			}
			wantAttempts := 2
			if scenario == "same session" || scenario == "explicit no change" || scenario == "no change after refusal" || scenario == "no change over an older commit" {
				wantAttempts = 1
			}
			if code != 0 || err != nil || attempts != wantAttempts {
				t.Fatalf("MCP loop = %d, %v, %d attempts; want 0, nil, %d", code, err, attempts, wantAttempts)
			}
			if scenario == "no change over an older commit" {
				// The commit nobody reviewed in this run still owes the final review.
				cohort, err := tasks.LoadPendingReviews(repo, []string{filepath.Join(repo, tasksRoot)})
				if err != nil || len(cohort.Subjects) != 1 || cohort.Subjects[0].Task.Ref.ID != id {
					t.Fatalf("the close over an older commit owes no final review: %+v, %v", cohort.Subjects, err)
				}
			}
			if scenario == "explicit no change" || scenario == "no change after refusal" || scenario == "no change over an older commit" {
				if head := forkspace.GitOut(repo, "rev-parse", "HEAD"); head != start {
					t.Fatalf("no-change completion advanced HEAD: %s -> %s", start, head)
				}
				log, err := os.ReadFile(filepath.Join(repo, tasksRoot, stateDone, id, "log.md"))
				if err != nil || !strings.Contains(string(log), "The existing base implementation meets the task.") || !strings.Contains(string(log), "The required checklist and focused inspection passed.") {
					t.Fatalf("no-change completion lost its evidence: %s, %v", log, err)
				}
			}
		})
	}
}

// The loop's finalize step warns once under its "Task completed" line when the task it accepted
// keeps a compiled program or more than 25 MB in its folder, in the words `coop tasks done` uses,
// and the agent's tasks_complete result carried the same facts once. A folder of evidence stays
// quiet, names stay escaped, and the task completes with every file in place.
func TestLoopWarnsAboutBulkInACompletedTask(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	const elf = "\x7fELF\x02\x01\x01\x00"
	// What the run prints next starts a paragraph of its own instead of reading as part of the advice.
	const advice = "\n  For a file a build can recreate, record its commit, sha256 and build command in log.md instead.\n" +
		"\nFinal review remains pending for 1 accepted task"
	for _, tc := range []struct {
		name, file string // the one file in the task's artifacts/
		content    string
		mode       os.FileMode
		size       int64    // a sparse apparent size past content, when set
		want       []string // what follows "Task completed" must hold each; none means no warning
		agent      string   // what the agent's result must hold
		runs       string   // a second file the task commits, which runs on this computer
	}{
		{name: "program", file: "x\x1b[2Jy", content: elf, mode: 0o755,
			want: []string{
				"\n\n⚠ The task folder holds 1 compiled program\n\n",
				"      Programs: artifacts/x\\u001B[2Jy\n      Archived tasks keep their files until someone deletes them.\n" + advice,
			},
			agent: "\n\nThe task folder holds 1 compiled program.\nPrograms: artifacts/x\\u001B[2Jy\n"},
		{name: "oversized folder", file: "trace.jsonl", mode: 0o644, size: 25_000_001,
			want:  []string{"⚠ The task folder holds 25.0 MB\n", "      Largest: artifacts/trace.jsonl (25.0 MB), ", advice},
			agent: "\n\nThe task folder holds 25.0 MB.\nLargest: artifacts/trace.jsonl (25.0 MB), "},
		{name: "evidence", file: "gate.log", content: "ok\n", mode: 0o644},
		{name: "a file that runs on this computer", file: "gate.log", content: "ok\n", mode: 0o644, runs: "crates/core/build.rs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			repo, git := gitrepo.New(t)
			writeTaskFile(t, filepath.Join(repo, ".gitignore"), ".agent/\n")
			git("add", ".gitignore")
			git("commit", "-m", "base")
			id := "ship-it"
			dir := filepath.Join(repo, tasksRoot, stateTodo, id)
			writeTaskFile(t, filepath.Join(dir, "task.md"), "# Ship it\n- [x] required checks passed\n")
			writeTaskFile(t, filepath.Join(dir, "state.md"), "# State — Ship it\n\n**Status:** in progress\n**Done so far:** verified\n**Next action:** complete\n**Traps:** none\n")
			writeTaskFile(t, filepath.Join(dir, "log.md"), "# Log — Ship it\n\n- Shipped it after the required checks passed.\n")
			artifact := filepath.Join(dir, "artifacts", tc.file)
			writeTaskFile(t, artifact, tc.content)
			if err := os.Chmod(artifact, tc.mode); err != nil {
				t.Fatal(err)
			}
			if tc.size > 0 {
				if err := os.Truncate(artifact, tc.size); err != nil {
					t.Fatal(err)
				}
			}
			cfg := openConfig(&config.Config{RepoOverride: repo, ConfigDir: t.TempDir(), Homes: true})
			c := New(cfg, runtime.Runtime{Name: "true"}, "test", Host{})
			attempts := 0
			var reply string
			c.boxRun = func(s box.RunSpec) (int, error) {
				if attempts++; attempts > 1 || s.TaskTools == nil {
					t.Fatalf("unexpected attempt %d without usable task tools", attempts)
				}
				writeTaskFile(t, filepath.Join(s.Repo, "answer.txt"), "implemented\n")
				runWorkerGit(git, s.Repo, "add", "answer.txt")
				if tc.runs != "" {
					writeTaskFile(t, filepath.Join(s.Repo, tc.runs), "fn main() {}\n")
					runWorkerGit(git, s.Repo, "add", tc.runs)
				}
				runWorkerGit(git, s.Repo, "commit", "-m", "Ship it\n\nCoop-Task: "+id)
				client, server := net.Pipe()
				ctx, cancel := context.WithCancel(context.Background())
				done := make(chan error, 1)
				go func() { done <- s.TaskTools.Serve(ctx, server) }()
				defer func() { cancel(); client.Close(); server.Close(); <-done }()
				if err := client.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
					t.Fatal(err)
				}
				reader, encoder := bufio.NewReader(client), json.NewEncoder(client)
				for _, call := range []map[string]any{
					{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "2024-11-05", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "test", "version": "0"}}},
					{"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": map[string]any{"name": "tasks_complete", "arguments": map[string]any{"id": id, "unrun_checks": []string{}}}},
				} {
					if err := encoder.Encode(call); err != nil {
						t.Fatal(err)
					}
					line, err := reader.ReadBytes('\n')
					if err != nil {
						t.Fatal(err)
					}
					var result struct {
						Result struct {
							Content []struct{ Text string }
							IsError bool
						}
					}
					if err := json.Unmarshal(line, &result); err != nil || result.Result.IsError {
						t.Fatalf("MCP %v: %s, %v", call["method"], line, err)
					}
					if len(result.Result.Content) > 0 {
						reply = result.Result.Content[0].Text
					}
				}
				_, err := io.WriteString(s.Stdout, "{\"type\":\"result\",\"subtype\":\"success\",\"is_error\":false,\"num_turns\":1,\"result\":\"done\"}\n")
				return 0, err
			}
			var code int
			var err error
			output := captureStderr(t, func() {
				code, err = c.Run(RunSpec{Repo: repo, Image: "fixture", Agent: "claude", Queues: []string{tasksRoot}, Sink: io.Discard, MaxTasks: 1, Rotation: ladder.NewRotation([]agents.Target{target("claude", "test")})})
			})
			if code != 0 || err != nil {
				t.Fatalf("loop = (%d, %v), want a completed task despite the warning\n%s", code, err, output)
			}
			_, after, found := strings.Cut(output, "✓ Task completed: Ship it")
			if !found {
				t.Fatalf("no completion line:\n%s", output)
			}
			if n, want := strings.Count(output, "The task folder "), min(len(tc.want), 1); n != want {
				t.Errorf("the terminal shows the warning %d times, want %d:\n%s", n, want, output)
			}
			if n, want := strings.Count(reply, "The task folder "), min(len(tc.want), 1); n != want {
				t.Errorf("the agent's result holds the warning %d times, want %d:\n%s", n, want, reply)
			}
			for _, want := range tc.want {
				if !strings.Contains(after, want) {
					t.Errorf("the completion lacks %q:\n%s", want, output)
				}
			}
			if !strings.Contains(reply, tc.agent) {
				t.Errorf("the agent's result lacks %q:\n%s", tc.agent, reply)
			}
			if strings.Contains(output, "\x1b[2J") || strings.Contains(reply, "\x1b[2J") {
				t.Errorf("a raw control sequence reached the terminal or the agent:\n%q\n%q", output, reply)
			}
			// Under the completion line: what the task's commit changed that runs on this computer,
			// and no such lines for a task that changed none.
			if rows := "\n  Runs on this computer\n    " + tc.runs + " — cargo build\n"; tc.runs != "" && !strings.HasPrefix(after, " · 1/1 subtasks"+rows) {
				t.Errorf("the completion lacks %q right under its line:\n%s", rows, output)
			}
			if tc.runs == "" && strings.Contains(output, "Runs on this computer") {
				t.Errorf("a task that changed no such file lists some:\n%s", output)
			}
			info, err := os.Stat(filepath.Join(repo, tasksRoot, stateDone, id, "artifacts", tc.file))
			if err != nil || info.Size() != max(tc.size, int64(len(tc.content))) {
				t.Errorf("the archived task lost its file: %v, %v", info, err)
			}
		})
	}
}

func TestAssignedNoChangeCompletionPreservesUnrelatedIndex(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	repo, git := gitrepo.New(t)
	git("commit", "--allow-empty", "-m", "base")
	base := forkspace.GitOut(repo, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(repo, "unrelated.txt"), []byte("another task\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", "unrelated.txt")
	baseline, err := tasks.CaptureCheckoutSnapshot(repo)
	if err != nil {
		t.Fatal(err)
	}
	stagedBefore := forkspace.GitOut(repo, "diff", "--cached")
	if err := checkAssignedCompletion(repo, base, "decision", nil, nil); err == nil {
		t.Fatal("ordinary implementation completion without a binding was accepted")
	} else {
		for _, want := range []string{"tasks_complete", "already_satisfied", "could_not_reproduce", "wont_fix", "reason", "evidence", "tasks_block"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("refusal omitted no-change recovery %q: %v", want, err)
			}
		}
		if strings.Contains(err.Error(), "--allow-empty") {
			t.Errorf("refusal still prescribes a fake commit: %v", err)
		}
	}
	if err := checkNoChangeCompletion(repo, base, "decision", baseline, tasks.NoChangeCompletionAuthority{}); err != nil {
		t.Fatalf("explicit no-change completion refused: %v", err)
	}
	if head := forkspace.GitOut(repo, "rev-parse", "HEAD"); head != base {
		t.Fatalf("no-change completion advanced history: %s", head)
	}
	if staged := forkspace.GitOut(repo, "diff", "--cached"); staged != stagedBefore {
		t.Fatalf("no-change completion disturbed unrelated index: %q", staged)
	}
}

// The loop's own acceptance path, not just the authority underneath it: a worker that inherits
// staged work, rewrites its content, and leaves every status label identical must be refused here.
func TestAssignedNoChangeCompletionRejectsSameStatusRewrite(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	repo, git := gitrepo.New(t)
	git("commit", "--allow-empty", "-m", "base")
	base := forkspace.GitOut(repo, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(repo, "unrelated.txt"), []byte("another task\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", "unrelated.txt")
	baseline, err := tasks.CaptureCheckoutSnapshot(repo)
	if err != nil {
		t.Fatal(err)
	}
	before := forkspace.GitOut(repo, "status", "--porcelain", "--untracked-files=all")

	// Same path, same staged state, different bytes.
	if err := os.WriteFile(filepath.Join(repo, "unrelated.txt"), []byte("smuggled work\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", "unrelated.txt")
	if after := forkspace.GitOut(repo, "status", "--porcelain", "--untracked-files=all"); after != before {
		t.Fatalf("the fixture moved a status label, so it does not test what it claims: %q vs %q", before, after)
	}
	if err := checkNoChangeCompletion(repo, base, "decision", baseline, tasks.NoChangeCompletionAuthority{}); err == nil {
		t.Fatal("a same-status content rewrite completed as no-change")
	}
}

func TestWorkerTerminalCorrectionPromptReturnsExactBoundedError(t *testing.T) {
	got := workerTerminalCorrectionPrompt("task-a", 2, taskmcp.AssignedTerminalRefusal{
		Action: "tasks_block",
		Detail: "missing required fields: question, why, options, recommendation; resend the complete arguments object.",
	})
	for _, want := range []string{
		"TERMINAL TASK CORRECTION ONLY (2 of 2)",
		"rejected tasks_block action",
		"missing required fields: question, why, options, recommendation; resend the complete arguments object.",
		"Do not inspect or re-analyze source",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("correction prompt omitted %q:\n%s", want, got)
		}
	}
	if strings.Count(got, "missing required fields:") != 1 {
		t.Fatalf("validation error was rewritten or duplicated:\n%s", got)
	}
}

// A terminal-correction stop names its cause and the worker's last refused close on one line, which
// the stop message wraps and log.md keeps as one entry. The refusal is the tool's text, whose repair
// steps for the worker can run long, so it is cut; a box's control bytes never reach either.
func TestTerminalCorrectionStopNamesTheRefusedClose(t *testing.T) {
	capped := fmt.Errorf("task task-a remained in progress after %d terminal corrections", maxWorkerTerminalCorrections)
	if got, want := terminalCorrectionStop(capped, taskmcp.AssignedTerminalRefusal{}), "Task task-a remained in progress after 2 terminal corrections."; got != want {
		t.Errorf("stop without a refusal = %q, want %q", got, want)
	}
	got := terminalCorrectionStop(capped, taskmcp.AssignedTerminalRefusal{
		Action: "tasks_complete",
		Detail: "complete task-a: the task checklist is unfinished:\n\x1b[31m- [ ] required verification\x1b[0m\n" + strings.Repeat("repair step ", 100),
	})
	want := "Task task-a remained in progress after 2 terminal corrections. The worker's last tasks_complete call was refused: complete task-a: the task checklist is unfinished: - [ ] required verification repair step"
	if !strings.HasPrefix(got, want) || strings.ContainsAny(got, "\n\x1b") || !strings.HasSuffix(got, "…") || len([]rune(got)) > len([]rune(want))+maxStopRefusal {
		t.Errorf("stop with a refusal = %q, want one bounded line starting %q", got, want)
	}
}

// Two forks stopped for a person when a reopened task's rework landed as a follow-up commit: a normal
// completion wanted a new binding, and the refusal sent the worker to already_satisfied, which a
// bound task cannot use. The refusal now names the fold into the bound commit, and following it
// completes the task.
func TestReopenedTaskFixedInAFollowUpCommitCompletes(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	for _, rework := range []bool{true, false} {
		t.Run(map[bool]string{true: "fixed in a follow-up commit", false: "nothing needed changing"}[rework], func(t *testing.T) {
			repo, git := gitrepo.New(t)
			writeTaskFile(t, filepath.Join(repo, "answer.txt"), "first\n")
			git("add", "answer.txt")
			git("commit", "-q", "-m", "Ship it\n\nCoop-Task: task")
			bound := forkspace.GitOut(repo, "rev-parse", "--short", "HEAD")
			base := forkspace.GitOut(repo, "rev-parse", "HEAD") // the review reopened it; this attempt starts here
			if rework {
				writeTaskFile(t, filepath.Join(repo, "answer.txt"), "fixed\n")
				git("commit", "-q", "-am", "Fix the review finding")
			}
			err := checkAssignedCompletion(repo, base, "task", nil, nil)
			if !errors.Is(err, errCompletionBinding) {
				t.Fatalf("an unbound follow-up completed, or lost its bounded recovery: %v", err)
			}
			for _, want := range []string{
				"already has its bound commit " + bound + " from before this attempt", "outcome is refused",
				"git log " + bound + "..HEAD", "git reset --soft " + bound, "git commit --amend --no-edit --only -- <changed paths>",
				"Coop-Recovery: <current UTC timestamp>", "retry tasks_complete without outcome", "block with tasks_block",
			} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("bound rework refusal lacks %q: %v", want, err)
				}
			}
			if strings.Contains(err.Error(), "outcome already_satisfied") {
				t.Fatalf("the refusal still sends a bound task to an outcome it cannot use: %v", err)
			}
			if rework {
				git("reset", "--soft", bound)
				git("commit", "-q", "--amend", "--no-edit", "--only", "--", "answer.txt")
			} else {
				git("commit", "-q", "--amend", "--only", "--no-edit", "--trailer", "Coop-Recovery: 2026-11-05T12:00:00Z")
			}
			if err := checkAssignedCompletion(repo, base, "task", nil, nil); err != nil {
				t.Fatalf("following the recipe did not complete the task: %v", err)
			}
			want := "first\n"
			if rework {
				want = "fixed\n"
			}
			if got := forkspace.GitOut(repo, "show", "HEAD:answer.txt"); got+"\n" != want || len(tasks.CommitsForTask(repo, "", "task")) != 1 {
				t.Fatalf("history after the fold: answer %q, bindings %v", got, tasks.CommitsForTask(repo, "", "task"))
			}
		})
	}
}

// N1 of the 2026-11-20 live pass: an attempt made two bound commits and was refused ("a task binds
// one commit, so make the follow-ups unbound"). The next attempt did that, amending the follow-up to
// drop its trailer, and was refused again with no way on, since the bound commit left was from before
// it. The second refusal now names the fold into that commit, and following it completes the task.
func TestFollowingTheMakeItUnboundAdviceInTheNextAttemptCompletes(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	start := forkspace.GitOut(repo, "rev-parse", "HEAD")
	writeTaskFile(t, filepath.Join(repo, "a.txt"), "a\n")
	git("add", "a.txt")
	git("commit", "-q", "-m", "First part\n\nCoop-Task: task")
	first := forkspace.GitOut(repo, "rev-parse", "--short", "HEAD")
	writeTaskFile(t, filepath.Join(repo, "b.txt"), "b\n")
	git("add", "b.txt")
	git("commit", "-q", "-m", "Second part\n\nCoop-Task: task")
	if err := checkAssignedCompletion(repo, start, "task", nil, nil); err == nil || !strings.Contains(err.Error(), "make the follow-ups unbound") {
		t.Fatalf("first attempt with two bound commits = %v; want the make-it-unbound refusal", err)
	}
	// The next attempt starts where the refused one ended and follows that advice.
	base := forkspace.GitOut(repo, "rev-parse", "HEAD")
	git("commit", "-q", "--amend", "-m", "Second part")
	err := checkAssignedCompletion(repo, base, "task", nil, nil)
	if !errors.Is(err, errCompletionBinding) || !strings.Contains(err.Error(), "git reset --soft "+first) ||
		!strings.Contains(err.Error(), "git commit --amend --no-edit --only -- <changed paths>") {
		t.Fatalf("second attempt after making the follow-up unbound = %v; want the fold into %s", err, first)
	}
	git("reset", "--soft", first)
	git("commit", "-q", "--amend", "--no-edit", "--only", "--", "b.txt")
	if err := checkAssignedCompletion(repo, base, "task", nil, nil); err != nil {
		t.Fatalf("following the printed fold did not complete the task: %v", err)
	}
	if bound := tasks.CommitsForTask(repo, "", "task"); len(bound) != 1 || forkspace.GitOut(repo, "show", "HEAD:b.txt") != "b" {
		t.Fatalf("history after the fold: bindings %v", bound)
	}
}

// The fold rewrites the bound commit. When an upstream or the fork's parent branch already has it,
// the refusal must not send an agent to rewrite shared history: it says to block for a person, and
// what the completion check refuses is unchanged.
func TestBoundReworkOnAPublishedCommitSaysToBlock(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	repo, git := gitrepo.New(t)
	writeTaskFile(t, filepath.Join(repo, "answer.txt"), "first\n")
	git("add", "answer.txt")
	git("commit", "-q", "-m", "Ship it\n\nCoop-Task: task")
	bound := forkspace.GitOut(repo, "rev-parse", "--short", "HEAD")
	git("update-ref", "refs/remotes/origin/main", "HEAD") // pushed, or the parent of a fork's clone
	base := forkspace.GitOut(repo, "rev-parse", "HEAD")
	writeTaskFile(t, filepath.Join(repo, "answer.txt"), "fixed\n")
	git("commit", "-q", "-am", "Fix the review finding")
	err := checkAssignedCompletion(repo, base, "task", nil, nil)
	if !errors.Is(err, errCompletionBinding) {
		t.Fatalf("an unbound follow-up of a published bound commit completed: %v", err)
	}
	for _, want := range []string{"already has its bound commit " + bound + " from before this attempt", "never reset, amend or rebase it", "Block the task with tasks_block"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("published bound rework refusal lacks %q: %v", want, err)
		}
	}
	for _, rewrite := range []string{"reset --soft", "--amend", "Coop-Recovery"} {
		if strings.Contains(err.Error(), rewrite) {
			t.Errorf("published bound rework refusal still offers a rewrite (%q): %v", rewrite, err)
		}
	}
}

// A task committed long ago, with other work above its commit, has no commit to add and none to
// amend. A worker that tried a normal completion without committing is told the call that closes it.
func TestBoundTaskBelowHeadIsSentToTheNoChangeOutcome(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	repo, git := gitrepo.New(t)
	git("commit", "--allow-empty", "-q", "-m", "Ship it\n\nCoop-Task: task")
	bound := forkspace.GitOut(repo, "rev-parse", "--short", "HEAD")
	git("update-ref", "refs/remotes/origin/main", "HEAD")
	git("commit", "--allow-empty", "-q", "-m", "later work")
	base := forkspace.GitOut(repo, "rev-parse", "HEAD")
	err := checkAssignedCompletion(repo, base, "task", nil, nil)
	if !errors.Is(err, errCompletionBinding) {
		t.Fatalf("a completion with no commit passed: %v", err)
	}
	for _, want := range []string{bound + " from before this attempt, below HEAD", "retry tasks_complete with outcome already_satisfied", "block the task with tasks_block"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal lacks %q: %v", want, err)
		}
	}
	for _, rewrite := range []string{"reset --soft", "--amend", "Coop-Recovery"} {
		if strings.Contains(err.Error(), rewrite) {
			t.Errorf("refusal offers a rewrite (%q): %v", rewrite, err)
		}
	}
}

func TestAuditReworkOutcomeRefusalNamesTheNormalCompletion(t *testing.T) {
	for _, want := range []string{"outcome is refused", "re-close it with a normal completion, calling tasks_complete without outcome", "zero new commits"} {
		if !strings.Contains(errAuditReworkOutcome.Error(), want) {
			t.Errorf("audit rework outcome refusal lacks %q: %v", want, errAuditReworkOutcome)
		}
	}
}

// A box task tool's receipt cannot stand in for host-close proof: its binding still rejects the
// attempt with the task ids and why they count. A commit with two task trailers remains rejected.
func TestLoopRejectionNamesTheForeignCommit(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	for _, tc := range []struct {
		name, message string
		boxClose      bool
		want          func(sha string) string
	}{
		{name: "one commit binds two tasks", message: "Close two tasks\n\nCoop-Task: task-a\nCoop-Task: task-b",
			want: func(sha string) string {
				return "Commit " + sha + " carries 2 Coop-Task trailers (task-a, task-b); one commit can bind only one task."
			}},
		{name: "a commit binds a task the box closed", message: "Close task-a\n\nCoop-Task: task-a", boxClose: true,
			want: func(sha string) string {
				return "Commit " + sha + " binds task task-a, which moved to done during this attempt."
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			repo, git := gitrepo.New(t)
			writeTaskFile(t, filepath.Join(repo, ".gitignore"), ".agent/\n")
			git("add", ".gitignore")
			git("commit", "-m", "base")
			root := filepath.Join(repo, tasksRoot)
			for _, id := range []string{"decision", "task-a", "task-b"} {
				writeTaskFile(t, filepath.Join(root, stateTodo, id, "task.md"), "# "+id+"\n- [x] verified\n")
			}
			cfg := openConfig(&config.Config{RepoOverride: repo, ConfigDir: t.TempDir(), Homes: true})
			c := New(cfg, runtime.Runtime{Name: "true"}, "test", Host{})
			foreign := ""
			c.boxRun = func(s box.RunSpec) (int, error) {
				if foreign != "" {
					t.Fatal("the loop started a second attempt after the rejection")
				}
				writeTaskFile(t, filepath.Join(s.Repo, "answer.txt"), "implemented\n")
				runWorkerGit(git, s.Repo, "add", "answer.txt")
				runWorkerGit(git, s.Repo, "commit", "-m", "Implement the contract\n\nCoop-Task: decision")
				// A foreign commit and close during the attempt; a box close must not gain host proof.
				runWorkerGit(git, s.Repo, "commit", "--allow-empty", "-m", tc.message)
				foreign = forkspace.GitOut(s.Repo, "rev-parse", "HEAD")[:12]
				for _, id := range []string{"task-a", "task-b"} {
					task, ok, err := tasks.CurrentTask(root, id)
					if err != nil || !ok {
						t.Fatalf("find %s: %v %v", id, ok, err)
					}
					if tc.boxClose && id == "task-a" {
						if _, err := tasks.CompleteBoxTask(repo, root, task, tasks.ClaimActor{}); err != nil {
							t.Fatalf("box task-tool completion of %s: %v", id, err)
						}
					} else if err := tasks.CompleteTrustedTask(repo, root, task); err != nil {
						t.Fatalf("host completion of %s: %v", id, err)
					}
				}
				_, err := io.WriteString(s.Stdout, "{\"type\":\"result\",\"subtype\":\"success\",\"is_error\":false,\"num_turns\":1,\"result\":\"done\"}\n")
				return 0, err
			}
			var code int
			var err error
			output := captureStderr(t, func() {
				code, err = c.Run(RunSpec{Repo: repo, Image: "fixture", Agent: "claude", Queues: []string{tasksRoot}, Sink: io.Discard, MaxTasks: 1, Rotation: ladder.NewRotation([]agents.Target{target("claude", "test")})})
			})
			if code != 1 || err == nil {
				t.Fatalf("loop = %d, %v; want the rejection\n%s", code, err, output)
			}
			flat := strings.Join(strings.Fields(output), " ")
			for _, want := range []string{"Task completion rejected", tc.want(foreign), "co:op cannot safely advance to another task.", "Retry this task: coop loop"} {
				if !strings.Contains(flat, want) {
					t.Errorf("refusal omitted %q:\n%s", want, output)
				}
			}
			if current, ok, err := tasks.CurrentTask(root, "decision"); err != nil || !ok || current.State != tasks.StateInProgress {
				t.Fatalf("rejected task = %v, %v, %v; want it kept in progress", current, ok, err)
			}
			log, err := os.ReadFile(filepath.Join(root, stateInProgress, "decision", "log.md"))
			if err != nil || !strings.Contains(string(log), "rejected because commit "+foreign) {
				t.Fatalf("the task's log does not name the foreign commit: %s, %v", log, err)
			}
		})
	}
}

func TestTouchedTasksConcurrentHostCompletionsOnlyExcludeNewArrivals(t *testing.T) {
	reopen := &tasks.AuditReopenRecord{TaskID: "reopened"}
	changed := []tasks.QueuedTask{
		{Item: tasks.Item{ID: "concurrent"}},
		{Item: tasks.Item{ID: "leased"}},
		{Item: tasks.Item{ID: "reopened"}},
		{Item: tasks.Item{ID: "baseline"}},
	}
	got := touchedTasks("leased", reopen, changed, map[string]bool{"baseline": true}, []string{"concurrent", "leased", "reopened", "baseline"})
	if _, ok := got["concurrent"]; ok {
		t.Fatalf("concurrent host arrival remains touched: %v", got)
	}
	for id, want := range map[string]string{
		"leased":   "is the task this attempt works on",
		"reopened": "is under review rework in this attempt",
		"baseline": "was already done, and its archived folder changed during this attempt",
	} {
		if got[id] != want {
			t.Errorf("touched reason for %s = %q, want %q", id, got[id], want)
		}
	}
}

// An audit-rework attempt gets the binding check every attempt gets: a box that forges a binding for
// an archived task while it reworks a reopened one is named at once, instead of the forgery staying
// below the next attempt's base.
func TestAuditReworkRejectionNamesAForgedBinding(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv(tasks.TestLeaseAuthorityRootEnv, t.TempDir())
	repo, git := gitrepo.New(t)
	writeTaskFile(t, filepath.Join(repo, ".gitignore"), ".agent/\n")
	git("add", ".gitignore")
	git("commit", "-m", "base")
	git("commit", "--allow-empty", "-m", "Implement the task\n\nCoop-Task: rework")
	root := filepath.Join(repo, tasksRoot)
	writeTaskFile(t, filepath.Join(root, stateInProgress, "rework", "task.md"), "# Rework\n- [ ] Fix the review finding\n")
	writeTaskFile(t, filepath.Join(root, stateDone, "archived", "task.md"), "# Archived\n- [x] shipped\n")
	record, err := tasks.CaptureAuditReopen(repo, "rework")
	if err != nil {
		t.Fatal(err)
	}
	if err := tasks.WriteAuditReopenRecord(root, record); err != nil {
		t.Fatal(err)
	}
	cfg := openConfig(&config.Config{RepoOverride: repo, ConfigDir: t.TempDir(), Homes: true})
	c := New(cfg, runtime.Runtime{Name: "true"}, "test", Host{})
	forged := ""
	c.boxRun = func(s box.RunSpec) (int, error) {
		if forged != "" {
			t.Fatal("the loop started a second attempt after the rejection")
		}
		runWorkerGit(git, s.Repo, "commit", "--allow-empty", "-m", "Close it\n\nCoop-Task: archived")
		forged = forkspace.GitOut(s.Repo, "rev-parse", "HEAD")[:12]
		_, err := io.WriteString(s.Stdout, "{\"type\":\"result\",\"subtype\":\"success\",\"is_error\":false,\"num_turns\":1,\"result\":\"done\"}\n")
		return 0, err
	}
	var code int
	output := captureStderr(t, func() {
		code, err = c.Run(RunSpec{Repo: repo, Image: "fixture", Agent: "claude", Queues: []string{tasksRoot}, Sink: io.Discard, MaxTasks: 1, Rotation: ladder.NewRotation([]agents.Target{target("claude", "test")})})
	})
	if code != 1 || err == nil {
		t.Fatalf("loop = %d, %v; want the rejection\n%s", code, err, output)
	}
	flat := strings.Join(strings.Fields(output), " ")
	for _, want := range []string{"Task completion rejected", "Commit " + forged + " binds task archived, which was already done before this attempt started.", "Retry this task: coop loop"} {
		if !strings.Contains(flat, want) {
			t.Errorf("refusal omitted %q:\n%s", want, output)
		}
	}
	if current, ok, err := tasks.CurrentTask(root, "rework"); err != nil || !ok || current.State != tasks.StateInProgress {
		t.Fatalf("rejected task = %v, %v, %v; want it kept in progress", current, ok, err)
	}
	log, err := os.ReadFile(filepath.Join(root, stateInProgress, "rework", "log.md"))
	if err != nil || !strings.Contains(string(log), "completion rejected because commit "+forged) || !strings.Contains(string(log), "host-authorized review rework") {
		t.Fatalf("the task's log does not name the forged commit under the audit remedy: %s, %v", log, err)
	}
}

// The loop names a task with a second binding when it starts, before any review: a final review
// cannot reopen that task, so its verdict would be lost. An archived task with two old bindings and
// no review that can reach it is not named: nothing can fix published history.
func TestLoopStartNamesATaskWithTwoBindings(t *testing.T) {
	for _, tc := range []struct {
		name, state string
	}{
		{name: "todo", state: stateTodo},
		{name: "in progress", state: stateInProgress},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
			t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			repo, git := gitrepo.New(t)
			writeTaskFile(t, filepath.Join(repo, ".gitignore"), ".agent/\n")
			git("add", ".gitignore")
			git("commit", "-m", "base")
			git("commit", "--allow-empty", "-m", "Old work\n\nCoop-Task: archived")
			git("commit", "--allow-empty", "-m", "Old follow up\n\nCoop-Task: archived")
			git("commit", "--allow-empty", "-m", "Ship it\n\nCoop-Task: shipped")
			first := forkspace.GitOut(repo, "rev-parse", "--short", "HEAD")
			git("commit", "--allow-empty", "-m", "Follow up\n\nCoop-Task: shipped")
			second := forkspace.GitOut(repo, "rev-parse", "--short", "HEAD")
			writeTaskFile(t, filepath.Join(repo, tasksRoot, stateDone, "archived", "task.md"), "# Archived\n- [x] verified\n")
			writeTaskFile(t, filepath.Join(repo, tasksRoot, tc.state, "shipped", "task.md"), "# Shipped\n- [ ] more\n")
			writeTaskFile(t, filepath.Join(repo, tasksRoot, stateTodo, "next", "task.md"), "# Next\n- [ ] work\n")
			cfg := openConfig(&config.Config{RepoOverride: repo, ConfigDir: t.TempDir(), Homes: true})
			c := New(cfg, runtime.Runtime{Name: "true"}, "test", Host{})
			refusal := &box.LaunchRefused{Err: errors.New("stop after startup")}
			c.boxRun = func(box.RunSpec) (int, error) { return -1, refusal }
			var err error
			output := captureStderr(t, func() {
				_, err = c.Run(RunSpec{Repo: repo, Image: "fixture", Agent: "claude", Queues: []string{tasksRoot}, Sink: io.Discard, MaxTasks: 1, Rotation: ladder.NewRotation([]agents.Target{target("claude", "test")})})
			})
			if !errors.Is(err, refusal) {
				t.Fatalf("loop = %v; want it stopped at the first launch\n%s", err, output)
			}
			flat := strings.Join(strings.Fields(output), " ")
			for _, want := range []string{"This task has more than one commit", `Task shipped has 2 commits carrying "Coop-Task: shipped": ` + second + " by ", first + " by ",
				"When its work is finished, close it outside a loop with coop tasks done shipped. A loop cannot finish it.", "coop tasks path shipped"} {
				if !strings.Contains(flat, want) {
					t.Errorf("startup omitted %q:\n%s", want, output)
				}
			}
			if strings.Contains(flat, "dropping its trailer") {
				t.Errorf("unfinished startup advised rewriting history:\n%s", output)
			}
			if strings.Contains(flat, "Task archived") {
				t.Errorf("startup named an archived task no review can reach:\n%s", output)
			}
		})
	}
}

func TestExtraBindingsCause(t *testing.T) {
	for _, tc := range []struct {
		name, state, want string
	}{
		{
			name:  "todo",
			state: tasks.StateTodo,
			want:  `Task task has 2 commits carrying "Coop-Task: task": abc by Ann, def by Bob. A task binds one commit. When its work is finished, close it outside a loop with coop tasks done task. A loop cannot finish it.`,
		},
		{
			name:  "in progress",
			state: tasks.StateInProgress,
			want:  `Task task has 2 commits carrying "Coop-Task: task": abc by Ann, def by Bob. A task binds one commit. When its work is finished, close it outside a loop with coop tasks done task. A loop cannot finish it.`,
		},
		{
			name:  "blocked",
			state: tasks.StateBlocked,
			want:  `Task task has 2 commits carrying "Coop-Task: task": abc by Ann, def by Bob. A task binds one commit. When its work is finished, close it outside a loop with coop tasks done task. A loop cannot finish it.`,
		},
		{
			name:  "done",
			state: tasks.StateDone,
			want:  `Task task has 2 commits carrying "Coop-Task: task": abc by Ann, def by Bob. A task binds one commit. A final review cannot reopen it until only one commit carries that trailer. Make the follow-up unbound by dropping its trailer, or file a new task for that work.`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := &tasks.ExtraBindingsError{TaskID: "task", Found: 2, Commits: []string{"abc by Ann", "def by Bob"}}
			got := strings.Join(strings.Fields(extraBindingsCause(e, tc.state)), " ")
			if got != tc.want {
				t.Errorf("extraBindingsCause() = %q, want %q", got, tc.want)
			}
		})
	}
}

// The final review takes every task closed during the run as a subject, so the loop marks itself
// running for the whole run, not only while a box works: a close that would accept several commits
// carrying one task's trailer refuses while that mark is held (tasks.HoldLoopRun).
func TestLoopMarksItselfRunningForTheWholeRun(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo, git := gitrepo.New(t)
	writeTaskFile(t, filepath.Join(repo, ".gitignore"), ".agent/\n")
	git("add", ".gitignore")
	git("commit", "-m", "base")
	root := filepath.Join(repo, tasksRoot)
	writeTaskFile(t, filepath.Join(root, stateTodo, "next", "task.md"), "# Next\n- [ ] work\n")
	cfg := openConfig(&config.Config{RepoOverride: repo, ConfigDir: t.TempDir(), Homes: true})
	c := New(cfg, runtime.Runtime{Name: "true"}, "test", Host{})
	launched, finish := make(chan struct{}), make(chan struct{})
	refusal := &box.LaunchRefused{Err: errors.New("stop after startup")}
	c.boxRun = func(box.RunSpec) (int, error) {
		close(launched)
		<-finish
		return -1, refusal
	}
	ran := make(chan error, 1)
	go func() {
		_, err := c.Run(RunSpec{Repo: repo, Image: "fixture", Agent: "claude", Queues: []string{tasksRoot}, Sink: io.Discard, MaxTasks: 1, Rotation: ladder.NewRotation([]agents.Target{target("claude", "test")})})
		ran <- err
	}()
	<-launched
	acquired := make(chan func() error, 1)
	go func() {
		release, err := tasks.HoldLoopRun(repo)
		if err != nil {
			t.Error(err)
			release = func() error { return nil }
		}
		acquired <- release
	}()
	select {
	case release := <-acquired:
		_ = release()
		close(finish)
		<-ran
		t.Fatal("the run mark was free while the loop ran")
	case <-time.After(300 * time.Millisecond):
	}
	close(finish)
	if err := <-ran; !errors.Is(err, refusal) {
		t.Fatalf("loop = %v; want it stopped at the first launch", err)
	}
	select {
	case release := <-acquired:
		if err := release(); err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the run mark stayed held after the loop exited")
	}
}

func TestAssignedCompletionFeedbackRejectsInvalidBindings(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	for _, tc := range []struct {
		name     string
		messages []string
	}{
		{"missing", []string{"work without trailer"}},
		{"malformed", []string{"work\n\nCoop-Task: task extra"}},
		{"duplicate", []string{"first\n\nCoop-Task: task", "second\n\nCoop-Task: task"}},
		{"archived foreign", []string{"forged\n\nCoop-Task: archived", "work\n\nCoop-Task: task"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, git := gitrepo.New(t)
			git("commit", "--allow-empty", "-m", "base")
			base := forkspace.GitOut(repo, "rev-parse", "HEAD")
			for _, message := range tc.messages {
				git("commit", "--allow-empty", "-m", message)
			}
			err := checkAssignedCompletion(repo, base, "task", nil, map[string]string{"archived": tasks.StateDone})
			if err == nil || !strings.Contains(err.Error(), "exactly one new and reachable") {
				t.Fatalf("invalid completion feedback = %v", err)
			}
		})
	}
}
