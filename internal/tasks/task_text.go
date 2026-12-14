package tasks

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
)

// readTaskFile reads the task.md of the task folder dir.
func readTaskFile(dir string) ([]byte, error) {
	root, err := OpenTaskMetadataRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return ReadTaskMetadataFile(root, "task.md")
}

// taskTextDigest identifies the text of a task.md that a person or an agent wrote. It leaves out the
// two frontmatter lines Coop itself rewrites on one copy alone: needs_host, which the host clears in
// the project's file while the fork's copy still holds it, and rank, which reordering another task
// renumbers.
func taskTextDigest(data []byte) string {
	text := withFrontmatterField(withFrontmatterField(string(data), needsHostField, ""), rankField, "")
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// withFieldOf returns content with the frontmatter line key of from, and with none when from has none.
func withFieldOf(content, from, key string) string {
	value := ""
	lines, _, _ := frontmatterLines(from)
	for _, line := range lines {
		if k, v, found := strings.Cut(strings.TrimSpace(line), ":"); found && strings.TrimSpace(k) == key {
			value = strings.TrimSpace(v)
			break
		}
	}
	return withFrontmatterField(content, key, value)
}

// withNeedsHostOf returns content with the needs_host line of from, and with none when from has none.
func withNeedsHostOf(content, from string) string {
	return withFieldOf(content, from, needsHostField)
}

// sameChecklist reports whether two task.md files hold the same subtasks with the same ticks.
func sameChecklist(a, b []byte) bool {
	_, bodyA := SplitFrontmatter(string(a))
	_, bodyB := SplitFrontmatter(string(b))
	doneA, labelsA := scanSubtasks(bodyA)
	doneB, labelsB := scanSubtasks(bodyB)
	return slices.Equal(doneA, doneB) && slices.Equal(labelsA, labelsB)
}

// TaskChecklistDiffersError stops a finished fork task from landing while the project's task.md,
// which a person edited while the task waited for review, holds another checklist than the fork's
// copy. The copy's ticked checklist is what the completion was checked against, and the copy cannot
// change after its review, so the project's file is the one to edit. Both files stay as they are.
type TaskChecklistDiffersError struct {
	ID            string
	Project, Fork string // the two task.md files
}

func (e *TaskChecklistDiffersError) Error() string {
	return fmt.Sprintf("task %s: task.md changed in the project (%s) and its checklist is not the one the fork finished (%s); make the checklist lines in the project's file the same as in the fork's copy, then merge again",
		e.ID, e.Project, e.Fork)
}

// landKeepsProjectTaskText decides what the project's task.md of a finished fork task holds once the
// task lands. project and fork are the two files' bytes, and the error names their paths. Without a
// person's edit the fork's file lands. An edit that leaves the checklist as the fork finished it is
// kept: the completion was checked against those ticks, and the landed file still shows them. Any
// other edit stops the land. The rule needs no record of an earlier text, so replaying a land that
// stopped halfway decides the same.
func landKeepsProjectTaskText(id, projectPath, forkPath string, project, fork []byte) (bool, error) {
	switch {
	case taskTextDigest(project) == taskTextDigest(fork):
		return false, nil
	case sameChecklist(project, fork):
		return true, nil
	}
	return false, &TaskChecklistDiffersError{ID: id, Project: projectPath, Fork: forkPath}
}

// projectTaskTextChanged reports whether the project's task.md holds text its fork's copy lacks:
// the text changed since base, the digest of the text both copies last held, and the fork's copy
// does not hold the same change. onlyProject says the fork's copy still holds the text of base, so
// the project's text is the newer one. Without it both changed and nothing says which lines to keep.
// An assignment without a base, made before Coop recorded one, reports no change.
func projectTaskTextChanged(base string, project, fork []byte) (changed, onlyProject bool) {
	p, f := taskTextDigest(project), taskTextDigest(fork)
	if base == "" || p == base || p == f {
		return false, false
	}
	return true, f == base
}

// taskTextBaseAfterCoopWrite returns the digest of the text both copies last held (base) once Coop
// itself has written the same lines into both task.md files, as a feedback round is. The copy that
// held the text of base before the write holds it with those lines after, so projectTaskTextChanged
// goes on reporting what a person or the agent changed, and nothing for Coop's own lines. With
// neither copy at base both had changed already, and base stays.
func taskTextBaseAfterCoopWrite(base string, projectBefore, forkBefore, projectAfter, forkAfter []byte) string {
	switch base {
	case "":
	case taskTextDigest(projectBefore):
		return taskTextDigest(projectAfter)
	case taskTextDigest(forkBefore):
		return taskTextDigest(forkAfter)
	}
	return base
}

// TaskCopiesDifferError stops a fork from resuming a task whose task.md changed both in the project
// and in the fork's copy since the two last matched. Both files stay as they are. A hand-back that
// kept the project's file names the same two files in ProjectionResult.TaskCopiesDiffer, and does
// not stop.
type TaskCopiesDifferError struct {
	ID            string
	Project, Fork string // the two task.md files
}

func (e *TaskCopiesDifferError) Error() string {
	return fmt.Sprintf("task %s: task.md changed in the project (%s) and in the fork's copy (%s); make the two files the same, then run the fork again",
		e.ID, e.Project, e.Fork)
}

// ForkTaskFiles returns the task.md of task id in the project's queue root, and the task.md of the
// copy the fork that holds the task works from. The copy is named only after it passes the checks a
// resume makes, so a copy left by an earlier assignment or another fork is never returned. project
// is set whenever the task exists, also when the error says why the copy cannot be named.
func ForkTaskFiles(authorityRepo, root, id string) (project, fork string, err error) {
	item, ok, err := CurrentTask(root, id)
	if err != nil {
		return "", "", err
	}
	if !ok {
		return "", "", fmt.Errorf("task %s is not in %s", id, root)
	}
	project = filepath.Join(item.Dir, "task.md")
	record, owned, err := ReadTaskOwnerRecord(root, id)
	if err != nil {
		return project, "", err
	}
	if !owned || record.Kind != TaskOwnerFork || record.Fork == nil {
		return project, "", errors.New("no fork holds the task")
	}
	result, err := ValidateForkProjection(authorityRepo, root, id, *record.Fork)
	if err != nil {
		return project, "", err
	}
	return project, filepath.Join(result.Item.Dir, "task.md"), nil
}
