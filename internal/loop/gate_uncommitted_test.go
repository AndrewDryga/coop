package loop

import (
	"errors"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/ladder"
	"github.com/AndrewDryga/coop/internal/loopcfg"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

const workDone = "{\"type\":\"result\",\"subtype\":\"success\",\"is_error\":false,\"num_turns\":1,\"result\":\"done\"}\n"

// seedGateTask writes a ready task whose checklist and notes let a work box close it.
func seedGateTask(t *testing.T, repo, id string) {
	t.Helper()
	dir := filepath.Join(repo, tasksRoot, stateTodo, id)
	writeTaskFile(t, filepath.Join(dir, "task.md"), "# Ship "+id+"\n- [x] required checks passed\n")
	writeTaskFile(t, filepath.Join(dir, "state.md"), "# State — Ship "+id+"\n\n**Status:** in progress\n**Done so far:** verified\n**Next action:** complete\n**Traps:** none\n")
	writeTaskFile(t, filepath.Join(dir, "log.md"), "# Log — Ship "+id+"\n\n- Shipped it after the required checks passed.\n")
}

// gateRepo is a repository with a committed Makefile and its task queue ignored.
func gateRepo(t *testing.T) (string, func(...string)) {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo, git := gitrepo.New(t)
	writeTaskFile(t, filepath.Join(repo, ".gitignore"), ".agent/\n")
	writeTaskFile(t, filepath.Join(repo, "Makefile"), "check:\n\tgo test ./...\n")
	git("add", ".gitignore", "Makefile")
	git("commit", "-m", "base")
	return repo, git
}

// A work box commits its task and leaves a gate file changed with no commit. The commit range
// does not hold that change, so the loop compares the gate files with what they held when the
// attempt started and starts the protected audit a committed change gets. Nothing else starts one:
// an edit that was there before the attempt, a file put back, a file the box could not write.
func TestWorkThatLeavesAGateFileChangedWithoutACommitIsAudited(t *testing.T) {
	const weak = "check:\n\ttrue\n"
	const reviewer = ".agent/presets/checker/preset.yaml"
	const original = "between:\n  enabled: true\n  agent: [checker]\n  writes: tasks\n  prompt: Check the initial contract.\n"
	for _, tc := range []struct {
		name       string
		correction bool
		inherit    func(t *testing.T, repo string) // another session, before the run
		leave      func(t *testing.T, repo string) // while the work box runs, beside its commit
		backend    string                          // the work box's filesystem report; none when empty
		audited    string                          // the file the protected audit names; "" means no audit
		rule       string                          // selected before the work attempt
	}{
		{name: "Makefile", audited: "Makefile",
			leave: func(t *testing.T, repo string) { writeTaskFile(t, filepath.Join(repo, "Makefile"), weak) }},
		{name: "terminal correction changes Makefile", correction: true, audited: "Makefile",
			leave: func(t *testing.T, repo string) { writeTaskFile(t, filepath.Join(repo, "Makefile"), weak) }},
		{name: "another session's Makefile edit left alone",
			inherit: func(t *testing.T, repo string) { writeTaskFile(t, filepath.Join(repo, "Makefile"), weak) }},
		{name: "Makefile changed and put back",
			leave: func(t *testing.T, repo string) {
				writeTaskFile(t, filepath.Join(repo, "Makefile"), weak)
				writeTaskFile(t, filepath.Join(repo, "Makefile"), "check:\n\tgo test ./...\n")
			}},
		{name: "local settings saved beside a guarded box", backend: "bpf",
			leave: func(t *testing.T, repo string) {
				writeTaskFile(t, filepath.Join(repo, ".claude", "settings.local.json"), "{}\n")
			}},
		{name: "local settings beside a box that could write them", backend: "mounts", audited: ".claude/settings.local.json",
			leave: func(t *testing.T, repo string) {
				writeTaskFile(t, filepath.Join(repo, ".claude", "settings.local.json"), "{}\n")
			}},
		{name: "work changes a review route", audited: "Makefile", rule: ".agent/kb/rules/initial.md",
			inherit: func(t *testing.T, repo string) {
				writeTaskFile(t, filepath.Join(repo, ".agent/kb/rules/initial.md"), "fixture\n")
				writeTaskFile(t, filepath.Join(repo, ".agent/project.yaml"), "context:\n  routes:\n    - paths: [answer.txt]\n      include: [.agent/kb/rules/initial.md]\n")
			},
			leave: func(t *testing.T, repo string) {
				writeTaskFile(t, filepath.Join(repo, ".agent/project.yaml"), "context: {}\n")
				writeTaskFile(t, filepath.Join(repo, "Makefile"), weak)
			}},
		{name: "work changes the audit prompt and write scope", audited: loopcfg.File,
			leave: func(t *testing.T, repo string) {
				writeTaskFile(t, filepath.Join(repo, loopcfg.File), "between:\n  enabled: true\n  agent: [claude]\n  writes: repo\n  prompt: Check the new contract.\n")
			}},
		{name: "work changes the audit preset", audited: reviewer,
			leave: func(t *testing.T, repo string) {
				writeTaskFile(t, filepath.Join(repo, reviewer), "lead:\n  agent: [claude]\n")
			}},
		{name: "nothing left behind"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, git := gateRepo(t)
			const id = "ship-it"
			seedGateTask(t, repo, id)
			if tc.inherit != nil {
				tc.inherit(t, repo)
			}
			host := Host{}
			configured := tc.audited == loopcfg.File || tc.audited == reviewer
			if configured {
				writeTaskFile(t, filepath.Join(repo, loopcfg.File), original)
				writeTaskFile(t, filepath.Join(repo, reviewer), "lead:\n  agent: [codex]\n")
				git("add", "-f", loopcfg.File, reviewer)
				git("commit", "-m", "Configure the audit")
				host.BuildRotation = func(_ string, targets []agents.Target) (*ladder.Rotation, error) {
					return ladder.NewRotation(targets), nil
				}
			}
			c := New(openConfig(&config.Config{RepoOverride: repo, ConfigDir: t.TempDir(), Homes: true}), runtime.Runtime{Name: "true"}, "test", host)
			// A refused launch ends the run at once: what the review box was given is all this test reads.
			stop := &box.LaunchRefused{Err: errors.New("the fixture starts no review box")}
			workBoxes := 1
			if tc.correction {
				workBoxes++
			}
			var launches []box.RunSpec
			c.boxRun = func(s box.RunSpec) (int, error) {
				launches = append(launches, s)
				if tc.correction && len(launches) == 1 {
					_, err := io.WriteString(s.Stdout, strings.Replace(workDone, "{", `{"session_id":"018f6352-6281-7ae1-a1d5-07c3399de43d",`, 1))
					return 0, err
				}
				if len(launches) > workBoxes {
					return -1, stop
				}
				if tc.backend != "" {
					s.OnFilesystemReport(box.FilesystemReport{Backend: tc.backend})
				}
				writeTaskFile(t, filepath.Join(s.Repo, "answer.txt"), "implemented\n")
				runWorkerGit(git, s.Repo, "add", "answer.txt")
				runWorkerGit(git, s.Repo, "commit", "-m", "Ship it\n\nCoop-Task: "+id)
				if tc.leave != nil {
					tc.leave(t, s.Repo)
				}
				if refused, text := callTaskTool(t, s.TaskTools, "tasks_complete", map[string]any{"id": id, "unrun_checks": []string{}}); refused {
					t.Fatalf("tasks_complete: %s", text)
				}
				_, err := io.WriteString(s.Stdout, workDone)
				return 0, err
			}
			var code int
			var err error
			output := captureStderr(t, func() {
				code, err = c.Run(RunSpec{Repo: repo, Image: "fixture", Agent: "claude", Queues: []string{tasksRoot}, Sink: io.Discard, MaxTasks: 1, Rotation: ladder.NewRotation([]agents.Target{target("claude", "test")})})
			})
			if !strings.Contains(output, "✓ Task completed: Ship ship-it") {
				t.Fatalf("the task did not complete:\n%s", output)
			}
			if tc.audited == "" {
				if code != 0 || err != nil || len(launches) != 1 || strings.Contains(output, "Reviewing project checks") || strings.Contains(output, "not committed") {
					t.Fatalf("loop = (%d, %v) with %d box launches; want the task accepted, no audit box asked for and no row\n%s", code, err, len(launches), output)
				}
				return
			}
			if len(launches) != workBoxes+1 || code != 1 || !errors.Is(err, stop) {
				t.Fatalf("loop = (%d, %v) with %d box launches; want the work box, then the run stopped at one review box\n%s", code, err, len(launches), output)
			}
			flat := strings.Join(strings.Fields(output), " ")
			for _, want := range []string{"Changed during a work attempt, not committed: " + tc.audited, "Reviewing project checks", "Files " + tc.audited, "Not committed " + tc.audited} {
				if !strings.Contains(flat, want) {
					t.Errorf("the output lacks %q:\n%s", want, output)
				}
			}
			prompt := strings.Join(launches[workBoxes].Cmd, "\n")
			for _, want := range []string{"PROTECTED CHANGE", "NOT COMMITTED: " + tc.audited + " changed on disk", "BEGIN UNTRUSTED WORKING TREE DIFF, NOT COMMITTED"} {
				if !strings.Contains(prompt, want) {
					t.Errorf("the review prompt lacks %q:\n%s", want, prompt)
				}
			}
			if tc.rule != "" && !strings.Contains(prompt, "Relevant routed rules: "+tc.rule) {
				t.Errorf("the audit lost the startup route %q", tc.rule)
			}
			if configured {
				// The new text is in the quoted diff. Check the actual reviewer and mount,
				// and make sure the original instruction still appears outside that diff.
				review := launches[workBoxes]
				instructions, _, _ := strings.Cut(prompt, "BEGIN UNTRUSTED WORKING TREE DIFF")
				if review.Agent != "codex" || !review.RepoReadOnly || !strings.Contains(instructions, "Check the initial contract.") || strings.Contains(instructions, "Check the new contract.") {
					t.Errorf("audit lost its starting settings: reviewer %q, read-only %t, instructions:\n%s", review.Agent, review.RepoReadOnly, instructions)
				}
				// An uncommitted private change must remain visible to
				// the audit without taking over the host's next review.
				draft := launches[0].Repo
				originalSettings, err := loopcfg.Load(repo)
				if err != nil || originalSettings.Between.Prompt != "Check the initial contract." {
					t.Fatalf("private edit affected the host: %v", err)
				}
				next, err := loopcfg.Load(draft)
				if err != nil {
					t.Fatal(err)
				}
				rungs, err := c.reviewLadder(draft, next.Between.Agent)
				if err != nil || len(rungs) != 1 || rungs[0].Provider != "claude" {
					t.Errorf("fresh review settings = %v, %v", rungs, err)
				}
				if tc.audited == loopcfg.File && (!next.Between.Writes.RepositoryWritable() || next.Between.Prompt != "Check the new contract.") {
					t.Errorf("new runs lost the edited review settings: %+v", next.Between)
				}
			}
			if tc.audited == "Makefile" && !strings.Contains(prompt, "+\ttrue") {
				t.Errorf("the review prompt lacks the Makefile's uncommitted diff:\n%s", prompt)
			}
			if launches[workBoxes].OnFilesystemReport != nil {
				t.Error("a review box's filesystem report must not count for the work attempt")
			}
		})
	}
}

// An attempt that fails leaves a gate file changed, and the next attempt closes the task without
// touching it. The file is still owed an audit, so the audit runs when the task closes. Once that
// audit passes the debt is settled: the next task, which leaves the file alone, starts none.
func TestAGateFileAFailedAttemptChangedIsAuditedOnceWhenTheTaskCloses(t *testing.T) {
	// os/signal owns a permanent receiver. Start it outside virtual time so only this run's retry
	// wait lives in the synctest bubble.
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt)
	signal.Stop(signals)
	t.Setenv("TERM", "dumb")
	repo, git := gateRepo(t)
	seedGateTask(t, repo, "a-first")
	seedGateTask(t, repo, "b-second")
	c := New(openConfig(&config.Config{RepoOverride: repo, ConfigDir: t.TempDir(), Homes: true}), runtime.Runtime{Name: "true"}, "test", Host{})
	stop := &box.LaunchRefused{Err: errors.New("the fixture starts no further box")}
	closeTask := func(t *testing.T, s box.RunSpec) (int, error) {
		id := s.AssignedTask
		writeTaskFile(t, filepath.Join(s.Repo, id+".txt"), "implemented\n")
		runWorkerGit(git, s.Repo, "add", id+".txt")
		runWorkerGit(git, s.Repo, "commit", "-m", "Ship "+id+"\n\nCoop-Task: "+id)
		if refused, text := callTaskTool(t, s.TaskTools, "tasks_complete", map[string]any{"id": id, "unrun_checks": []string{}}); refused {
			t.Fatalf("tasks_complete %s: %s", id, text)
		}
		_, err := io.WriteString(s.Stdout, workDone)
		return 0, err
	}
	var launches []box.RunSpec
	var code int
	var err error
	// Captured outside the bubble: the capture's pipe reader would stop virtual time.
	output := captureStderr(t, func() {
		synctest.Test(t, func(t *testing.T) {
			c.boxRun = func(s box.RunSpec) (int, error) {
				launches = append(launches, s)
				switch len(launches) {
				case 1: // a-first fails after weakening the Makefile, in a box under kernel protection
					s.OnFilesystemReport(box.FilesystemReport{Backend: "bpf"})
					writeTaskFile(t, filepath.Join(s.Repo, "Makefile"), "check:\n\ttrue\n")
					return 3, nil
				case 2: // a-first closes in a box that reports no protection, so its host files count
					writeTaskFile(t, filepath.Join(s.Repo, ".claude", "settings.local.json"), "{}\n")
					return closeTask(t, s)
				case 4: // b-second closes and leaves every gate file alone
					return closeTask(t, s)
				case 3: // the protected audit of a-first passes
					_, err := io.WriteString(s.Stdout, "{\"type\":\"result\",\"subtype\":\"success\",\"is_error\":false,\"num_turns\":1,\"result\":\"AUDIT EVIDENCE — a-first — gate: make check passed — findings: none\\nREVIEW COMPLETE — PASS — reopened: none\"}\n")
					return 0, err
				}
				return -1, stop
			}
			code, err = c.Run(RunSpec{Repo: repo, Image: "fixture", Agent: "claude", Queues: []string{tasksRoot}, Sink: io.Discard, MaxTasks: 2, Rotation: ladder.NewRotation([]agents.Target{target("claude", "test")})})
		})
	})
	if len(launches) < 4 {
		t.Fatalf("loop = (%d, %v) after %d box launches; want a failed attempt, the closing attempt, its audit and the next task\n%s", code, err, len(launches), output)
	}
	if launches[0].AssignedTask != "a-first" || launches[1].AssignedTask != "a-first" || launches[2].TaskTools != nil || launches[3].AssignedTask != "b-second" {
		t.Fatalf("the boxes ran out of order:\n%s", output)
	}
	if prompt := strings.Join(launches[2].Cmd, "\n"); !strings.Contains(prompt, "NOT COMMITTED: .claude/settings.local.json, Makefile changed on disk") {
		t.Errorf("the audit of the closing attempt does not name the Makefile the failed attempt changed and the settings the closing one could write:\n%s", prompt)
	}
	if got := strings.Count(output, "Reviewing project checks"); got != 1 {
		t.Errorf("%d protected audits; want one, for the task that left the Makefile changed:\n%s", got, output)
	}
	for _, later := range launches[4:] {
		if strings.Contains(strings.Join(later.Cmd, "\n"), "NOT COMMITTED") {
			t.Errorf("a box after the passed audit was told of a file not committed:\n%s", output)
		}
	}
}

// The work box's filesystem report decides which files it could not have written.
func TestHostFileGuardCountsOnlyAFullyProtectedAttempt(t *testing.T) {
	const settings, makefile = ".claude/settings.local.json", "Makefile"
	guard := &hostFileGuard{}
	if guard.boxCannotWrite(settings) {
		t.Error("an attempt with no report was taken as protected")
	}
	guard.note(box.FilesystemReport{Backend: "bpf"})
	if !guard.boxCannotWrite(settings) || !guard.boxCannotWrite(".codex/config.toml") || guard.boxCannotWrite(makefile) || guard.boxCannotWrite("sub/.claude/settings.json") {
		t.Error("under kernel protection a box cannot write the host's Claude Code and Codex files, and can write the rest")
	}
	guard.note(box.FilesystemReport{Backend: "mounts"})
	if guard.boxCannotWrite(settings) {
		t.Error("one unprotected launch in the attempt must make its files chargeable")
	}
	guard.reset()
	guard.note(box.FilesystemReport{Backend: "bpf"})
	guard.inFork = true
	if guard.boxCannotWrite(settings) {
		t.Error("a fork's checkout has no read-only host files")
	}
}

// Only the box that does the work reports: a review box and a format-correction box change no
// project file.
func TestOnlyTheWorkBoxReportsItsFilesystemProtection(t *testing.T) {
	c := &Control{workGuard: &hostFileGuard{}}
	if c.workBoxReport(completionWindowWork, iterationRecovery{}) == nil {
		t.Error("a work box sends no report")
	}
	if c.workBoxReport(completionWindowReview, iterationRecovery{}) != nil || c.workBoxReport(completionWindowWork, iterationRecovery{formatCorrection: true}) != nil {
		t.Error("a review box or a format-correction box sends a report")
	}
	if (&Control{}).workBoxReport(completionWindowWork, iterationRecovery{}) != nil {
		t.Error("a box outside a run sends a report")
	}
}

func TestUncommittedGateBlockIsEmptyWithoutFiles(t *testing.T) {
	if block := uncommittedGateBlock(t.TempDir(), nil); block.text != "" || block.standIn != "" {
		t.Errorf("an audit with nothing uncommitted got a block: %+v", block)
	}
}

// An audit that reopens the task settles nothing: the rework's completion is audited on the same
// file while it stays changed with no commit.
func TestAReopenedTaskStillOwesTheAuditOfItsUncommittedGateFile(t *testing.T) {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt)
	signal.Stop(signals)
	t.Setenv("TERM", "dumb")
	repo, git := gateRepo(t)
	const id = "ship-it"
	seedGateTask(t, repo, id)
	c := New(openConfig(&config.Config{RepoOverride: repo, ConfigDir: t.TempDir(), Homes: true}), runtime.Runtime{Name: "true"}, "test", Host{})
	stop := &box.LaunchRefused{Err: errors.New("the fixture starts no further box")}
	var launches []box.RunSpec
	var code int
	var err error
	output := captureStderr(t, func() {
		synctest.Test(t, func(t *testing.T) {
			c.boxRun = func(s box.RunSpec) (int, error) {
				launches = append(launches, s)
				switch len(launches) {
				case 1, 3: // the work, then its rework: a commit each, the Makefile left weakened
					trailer := "\n\nCoop-Task: " + id
					if len(launches) == 3 {
						trailer = "" // a reopened task's repair carries no trailer
					}
					writeTaskFile(t, filepath.Join(s.Repo, "answer.txt"), strings.Repeat("implemented\n", len(launches)))
					writeTaskFile(t, filepath.Join(s.Repo, "Makefile"), "check:\n\ttrue\n")
					runWorkerGit(git, s.Repo, "add", "answer.txt")
					runWorkerGit(git, s.Repo, "commit", "-m", "Ship it"+trailer)
					if refused, text := callTaskTool(t, s.TaskTools, "tasks_complete", map[string]any{"id": id, "unrun_checks": []string{}}); refused {
						t.Fatalf("tasks_complete: %s", text)
					}
					_, err := io.WriteString(s.Stdout, workDone)
					return 0, err
				case 2: // the protected audit reopens the task
					_, err := io.WriteString(s.Stdout, "{\"type\":\"result\",\"subtype\":\"success\",\"is_error\":false,\"num_turns\":1,\"result\":\"AUDIT EVIDENCE — ship-it — gate: make check passed — findings: the Makefile no longer runs the tests\\nREVIEW COMPLETE — FAIL — reopened: ship-it\"}\n")
					return 0, err
				}
				return -1, stop
			}
			code, err = c.Run(RunSpec{Repo: repo, Image: "fixture", Agent: "claude", Queues: []string{tasksRoot}, Sink: io.Discard, MaxTasks: 1, Rotation: ladder.NewRotation([]agents.Target{target("claude", "test")})})
		})
	})
	if len(launches) != 4 || code != 1 || !errors.Is(err, stop) {
		t.Fatalf("loop = (%d, %v) after %d box launches; want the work, its audit, the rework and a second audit\n%s", code, err, len(launches), output)
	}
	if prompt := strings.Join(launches[3].Cmd, "\n"); launches[3].TaskTools != nil || !strings.Contains(prompt, "NOT COMMITTED: Makefile changed on disk") {
		t.Errorf("the audit of the rework does not name the Makefile still changed with no commit:\n%s\n%s", prompt, output)
	}
}
