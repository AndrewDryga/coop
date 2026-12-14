package tasks

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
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

// withNeedsHostOf returns content with the needs_host line of from, and with none when from has none.
func withNeedsHostOf(content, from string) string {
	value := ""
	lines, _, _ := frontmatterLines(from)
	for _, line := range lines {
		if k, v, found := strings.Cut(strings.TrimSpace(line), ":"); found && strings.TrimSpace(k) == needsHostField {
			value = strings.TrimSpace(v)
			break
		}
	}
	return withFrontmatterField(content, needsHostField, value)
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

// TaskCopiesDifferError stops a fork from resuming a task whose task.md changed both in the project
// and in the fork's copy since the two last matched. Both files stay as they are.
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
