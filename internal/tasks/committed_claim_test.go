package tasks

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A session commits its task, ticks every subtask and ends before it closes the task. The list says
// that the work is committed and names the command that closes the task, and that command works.
func TestAStoppedOwnersCommittedTaskNamesItsClose(t *testing.T) {
	repo := initRepo(t)
	root := filepath.Join(repo, TasksRoot)
	owner, stop := sleeperActor(t, "claude")
	for _, id := range []string{"committed", "uncommitted", "unfinished"} {
		item := taskWithCompletedChecklist(t, root, StateInProgress, id)
		if id == "unfinished" {
			if err := RewriteSubtasks(item.Dir, []Subtask{{Text: "one", Done: true}, {Text: "two"}}); err != nil {
				t.Fatal(err)
			}
		}
		if code, err := tasksFolderMoveWith(root, []string{id}, StateInProgress, "claim", claimOptions{actor: owner}); code != 0 || err != nil {
			t.Fatalf("claim = %d, %v", code, err)
		}
		if id != "uncommitted" {
			commitConcurrentHostTask(t, repo, id)
		}
	}
	t.Chdir(repo)
	list := func() string {
		return captureStdout(t, func() {
			if _, err := tasksFolderList(root, false); err != nil {
				t.Error(err)
			}
		})
	}
	if out := list(); strings.Contains(out, "Work is committed") {
		t.Fatalf("the owner still works on it:\n%s", out)
	}
	stop()
	out := list()
	const command = "coop tasks done committed"
	if strings.Count(out, "Owner process has stopped") != 3 || strings.Count(out, "Work is committed · close it: ") != 1 || !strings.Contains(out, command) {
		t.Fatalf("listing after the owner stopped:\n%s", out)
	}
	if code, err := CmdTasksFolder(repo, root, strings.Fields(command)[2:]); code != 0 || err != nil {
		t.Fatalf("%s = %d, %v", command, code, err)
	}
	if _, err := os.Stat(filepath.Join(root, StateDone, "committed")); err != nil {
		t.Fatal(err)
	}
}
