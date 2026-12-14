package tasks

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// hostWaitText is a task.md as the box tool leaves it: the reason quoted on its own frontmatter line.
const hostWaitText = "---\nrank: 3\nneeds_host: \"build the box\"\nlabels: [setup]\n---\n# Set it up\n\nneeds_host: this body line stays.\n\n## Subtasks\n\n- [ ] run the checks\n"

func runResume(t *testing.T, project, root string, args ...string) (code int, stdout, stderr string, err error) {
	t.Helper()
	stderr = captureStderr(t, func() {
		stdout = captureStdout(t, func() { code, err = CmdTasksFolder(project, root, append([]string{"resume"}, args...)) })
	})
	return code, stdout, stderr, err
}

func TestResumeRemovesOnlyTheHostWaitLine(t *testing.T) {
	for _, state := range []string{StateTodo, StateInProgress} {
		t.Run(StateLabel(state), func(t *testing.T) {
			root := t.TempDir()
			file := filepath.Join(root, state, "setup", "task.md")
			writeTaskFile(t, file, hostWaitText)
			code, stdout, stderr, err := runResume(t, "", root, "setup")
			if err != nil || code != 0 || stdout != "" {
				t.Fatalf("resume = %d %v\n%s%s", code, err, stdout, stderr)
			}
			for _, want := range []string{"Resumed task: Set it up", "Removed needs_host: " + file} {
				if !strings.Contains(stderr, want) {
					t.Errorf("output lacks %q:\n%s", want, stderr)
				}
			}
			got, _ := os.ReadFile(file)
			if want := strings.Replace(hostWaitText, "needs_host: \"build the box\"\n", "", 1); string(got) != want {
				t.Fatalf("task.md =\n%s\nwant\n%s", got, want)
			}
			if item := mustTask(t, root, "setup"); item.NeedsHost != "" || item.State != state {
				t.Fatalf("task = %+v", item)
			}
			// It can run in a box again.
			assigned, err := AssignLoopTaskOnly([]string{root}, testLeaseOwner(), "")
			if err != nil || assigned.Lease == nil || assigned.Task.Item.ID != "setup" {
				t.Fatalf("assignment after resume = %+v, %v", assigned, err)
			}
			_ = assigned.Lease.Release()
		})
	}
}

func TestResumePrintsJSON(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, StateInProgress, "setup", "task.md")
	writeTaskFile(t, file, hostWaitText)
	code, stdout, stderr, err := runResume(t, "", root, "--json", "setup")
	if err != nil || code != 0 || stderr != "" {
		t.Fatalf("resume = %d %v\n%s", code, err, stderr)
	}
	var got struct {
		Version int      `json:"version"`
		ID      string   `json:"id"`
		State   string   `json:"state"`
		Changed []string `json:"changed"`
	}
	if err := json.Unmarshal([]byte(stdout), &got); err != nil {
		t.Fatalf("%v\n%s", err, stdout)
	}
	if got.Version != 1 || got.ID != "setup" || got.State != "in_progress" || len(got.Changed) != 1 || got.Changed[0] != file {
		t.Fatalf("document = %+v\n%s", got, stdout)
	}
}

// A refusal changes nothing, exits 1 and says why.
func TestResumeRefusals(t *testing.T) {
	read := func(t *testing.T, path string) string {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	t.Run("no marker", func(t *testing.T) {
		root := t.TempDir()
		file := filepath.Join(root, StateTodo, "plain", "task.md")
		writeTaskFile(t, file, "# Plain\n\n- [ ] work\n")
		code, _, _, err := runResume(t, "", root, "plain")
		if code != 1 || err == nil || !strings.Contains(err.Error(), "Could not resume plain") || !strings.Contains(err.Error(), "Its task.md has no needs_host line.") {
			t.Fatalf("resume = %d %v", code, err)
		}
		if read(t, file) != "# Plain\n\n- [ ] work\n" {
			t.Fatal("task.md changed")
		}
	})
	t.Run("unknown id", func(t *testing.T) {
		root := t.TempDir()
		writeTaskFile(t, filepath.Join(root, StateTodo, "setup", "task.md"), hostWaitText)
		code, _, _, err := runResume(t, "", root, "no-such-task")
		if code == 0 || err == nil || !strings.Contains(err.Error(), "no-such-task") {
			t.Fatalf("resume = %d %v", code, err)
		}
	})
	t.Run("no id", func(t *testing.T) {
		if code, _, _, err := runResume(t, "", t.TempDir()); code != 2 || err == nil {
			t.Fatalf("resume = %d %v", code, err)
		}
	})
	t.Run("blocked", func(t *testing.T) {
		root := t.TempDir()
		file := filepath.Join(root, StateBlocked, "setup", "task.md")
		writeTaskFile(t, file, hostWaitText)
		code, _, _, err := runResume(t, "", root, "setup")
		if code != 1 || err == nil || !strings.Contains(err.Error(), "It is blocked.") || read(t, file) != hostWaitText {
			t.Fatalf("resume = %d %v", code, err)
		}
	})
	t.Run("leased by a box", func(t *testing.T) {
		root := t.TempDir()
		file := filepath.Join(root, StateInProgress, "setup", "task.md")
		writeTaskFile(t, file, hostWaitText)
		lease, _, err := TryTaskLease(root, mustTask(t, root, "setup"), testLeaseOwner())
		if err != nil || lease == nil {
			t.Fatalf("lease: %v", err)
		}
		defer lease.Release()
		code, _, _, err := runResume(t, "", root, "setup")
		if code != 1 || err == nil || !strings.Contains(err.Error(), "It is leased by another controller: ") || !strings.Contains(err.Error(), "Nothing changed.") {
			t.Fatalf("resume = %d %v", code, err)
		}
		if read(t, file) != hostWaitText {
			t.Fatal("a leased task's task.md changed")
		}
	})
	t.Run("claimed by a live session", func(t *testing.T) {
		root := t.TempDir()
		file := filepath.Join(root, StateInProgress, "setup", "task.md")
		writeTaskFile(t, file, hostWaitText)
		// The session's supervisor is this test's process: it runs, and it is not the caller.
		session, err := SessionClaimActor("claude@zed", os.Getpid())
		if err != nil {
			t.Fatal(err)
		}
		claim, err := humanClaimRecord(root, mustTask(t, root, "setup"), session)
		if err != nil {
			t.Fatal(err)
		}
		if err := writeTaskOwnerRecord(root, claim); err != nil {
			t.Fatal(err)
		}
		_, err = ResumeHostTask("", root, mustTask(t, root, "setup"), ClaimActor{})
		var refused *HostResumeRefusal
		if !errors.As(err, &refused) || !strings.Contains(refused.Holder, "claimed by claude@zed (PID "+strconv.Itoa(os.Getpid())+")") {
			t.Fatalf("resume = %v", err)
		}
		if read(t, file) != hostWaitText {
			t.Fatal("a claimed task's task.md changed")
		}
		// The session that holds it may end its own wait.
		changed, err := ResumeHostTask("", root, mustTask(t, root, "setup"), session)
		if err != nil || len(changed) != 1 || changed[0] != file {
			t.Fatalf("the holder's resume = %v %v", changed, err)
		}
	})
	t.Run("a person's own claim", func(t *testing.T) {
		root := t.TempDir()
		file := filepath.Join(root, StateTodo, "setup", "task.md")
		writeTaskFile(t, file, hostWaitText)
		if code, err := tasksFolderMoveWith(root, []string{"setup"}, StateInProgress, "claim", claimOptions{}); err != nil || code != 0 {
			t.Fatalf("host claim: %d %v", code, err)
		}
		if code, _, _, err := runResume(t, "", root, "setup"); err != nil || code != 0 {
			t.Fatalf("resume = %d %v", code, err)
		}
		if item := mustTask(t, root, "setup"); item.NeedsHost != "" || item.State != StateInProgress {
			t.Fatalf("task = %+v", item)
		}
		if _, owned, err := ReadTaskClaim(root, "setup"); err != nil || !owned {
			t.Fatalf("the claim is gone: %v %v", owned, err)
		}
	})
}

// A fork's task has two task.md files. The command clears both and prints both, and the fork's next
// pass takes the task with the text a person wrote in the project's file.
func TestResumeClearsTheForkCopyToo(t *testing.T) {
	h := newTaskHandoff(t)
	h.pauseForHost("fetch the npm packages")
	project, fork := h.projectFile(), h.forkFile()
	h.edit(project, "- [ ] write the docs\n", "- [ ] write the docs\n"+hostEvidence)
	wantFork := strings.Replace(h.read(fork), "needs_host: \"fetch the npm packages\"\n", "", 1)

	code, _, stderr, err := runResume(t, h.repo, h.root, "host")
	if err != nil || code != 0 {
		t.Fatalf("resume = %d %v\n%s", code, err, stderr)
	}
	for _, want := range []string{"Removed needs_host: " + project, "Removed needs_host: " + fork} {
		if !strings.Contains(stderr, want) {
			t.Errorf("output lacks %q:\n%s", want, stderr)
		}
	}
	if strings.Contains(h.read(project), "needs_host") || !strings.Contains(h.read(project), hostEvidence) {
		t.Fatalf("project task.md:\n%s", h.read(project))
	}
	if h.read(fork) != wantFork {
		t.Fatalf("fork copy =\n%s\nwant\n%s", h.read(fork), wantFork)
	}
	// Nothing is left to remove.
	if code, _, _, err := runResume(t, h.repo, h.root, "host"); code != 1 || err == nil || !strings.Contains(err.Error(), "no needs_host line") {
		t.Fatalf("second resume = %d %v", code, err)
	}
	resumed := h.resume()
	if resumed.Outcome != ForkAssignmentSelected || !resumed.ProjectTaskCopied || !strings.Contains(h.read(h.forkFile()), hostEvidence) {
		t.Fatalf("the fork's next pass = %+v\n%s", resumed, h.read(h.forkFile()))
	}
}

// A person removed the project's line by hand: the command still clears the copy the agent reads.
func TestResumeClearsAForkCopyLeftBehind(t *testing.T) {
	h := newTaskHandoff(t)
	h.pauseForHost("fetch the npm packages")
	h.clearHostWait(h.projectFile())
	fork := h.forkFile()
	changed, err := ResumeHostTask(h.repo, h.root, mustTask(t, h.root, "host"), ClaimActor{})
	if err != nil || len(changed) != 1 || changed[0] != fork || strings.Contains(h.read(fork), "needs_host") {
		t.Fatalf("resume = %v %v\n%s", changed, err, h.read(fork))
	}
}

// A fork whose box works the task holds its lease: both files stay as they are.
func TestResumeLeavesAWorkingForkAlone(t *testing.T) {
	h := newTaskHandoff(t)
	h.pauseForHost("fetch the npm packages")
	project, fork := h.read(h.projectFile()), h.read(h.forkFile())
	lease, _, err := TryTaskLease(h.root, mustTask(t, h.root, "host"), testLeaseOwner())
	if err != nil || lease == nil {
		t.Fatalf("lease: %v", err)
	}
	defer lease.Release()
	code, _, _, err := runResume(t, h.repo, h.root, "host")
	if code != 1 || err == nil || !strings.Contains(err.Error(), "leased by another controller") {
		t.Fatalf("resume = %d %v", code, err)
	}
	if h.read(h.projectFile()) != project || h.read(h.forkFile()) != fork {
		t.Fatal("a file changed under a held task")
	}
}

// A copy that fails the fork's own checks stops the command before the project's file changes.
func TestResumeStopsOnAForkCopyItCannotCheck(t *testing.T) {
	h := newTaskHandoff(t)
	h.pauseForHost("fetch the npm packages")
	project := h.read(h.projectFile())
	if err := os.RemoveAll(filepath.Dir(h.forkFile())); err != nil {
		t.Fatal(err)
	}
	code, _, _, err := runResume(t, h.repo, h.root, "host")
	if code == 0 || err == nil || !strings.Contains(err.Error(), "check fork worker's copy of task host") {
		t.Fatalf("resume = %d %v", code, err)
	}
	if h.read(h.projectFile()) != project {
		t.Fatal("the project's task.md changed")
	}
}
