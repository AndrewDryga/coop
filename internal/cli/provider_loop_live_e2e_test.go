//go:build providerlivee2e

package cli

import (
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/loop"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/testutil/liveprovider"
	"github.com/AndrewDryga/coop/internal/testutil/procharness"
)

const providerLoopLiveFileLimit = 64 << 10

type providerLoopLiveBaseline struct {
	Repository liveprovider.RepositorySnapshot
	Admin      [32]byte
	Reflogs    map[string]string
}

func TestProviderLoopLiveCompatibility(t *testing.T) {
	testProviderLiveCompatibility(t, liveWorkflowLoop)
}

func providerLoopLiveTaskID(provider string) string { return "provider-live-loop-" + provider }

func providerLoopLiveFile(provider string) string { return "live-loop-" + provider + ".txt" }

func providerLoopLiveProposal() tasks.TaskDraft {
	return tasks.TaskDraft{
		Kind: tasks.ForkProposalTask, Title: "Native MCP proposal",
		Context:    "A disposable task-channel input qualification.",
		Acceptance: "The task channel preserves every supplied section and subtask.",
		Approach:   "Read the generated task and compare its exact fields.",
		Subtasks:   []string{"Verify the generated task fields"},
	}
}

func providerLoopLiveTaskBody(provider, marker string) string {
	taskID := providerLoopLiveTaskID(provider)
	file := providerLoopLiveFile(provider)
	proposal := providerLoopLiveProposal()
	args, _ := json.Marshal(map[string]any{
		"kind": proposal.Kind, "title": proposal.Title, "context": proposal.Context,
		"acceptance": proposal.Acceptance, "approach": proposal.Approach, "subtasks": proposal.Subtasks,
	})
	return fmt.Sprintf("# Live %s loop task\n\n"+
		"**Context:** Exercise one real provider against co:op's task-completion contract.\n\n"+
		"**Acceptance criteria:** Create `%s` containing exactly `%s` followed by one newline. Make no other tracked repository change. "+
		"Run `git diff --check` and stage only that file. Use the configured Git identity and run this command exactly once, without amending or making another commit:\n\n"+
		"`TZ=UTC git commit -m 'test: complete live loop task' -m 'Exercise the provider loop completion contract.' -m 'Coop-Task: %s'`\n\n"+
		"Update state.md through tasks_update_state and append log.md, check off the subtask without changing its text, then complete this task through tasks_complete as the final action. "+
		"Before completion, call tasks_propose exactly once successfully with these exact arguments: %s. Leave that generated proposal untouched in todo; do not work it.\n\n"+
		"**Approach:** Perform only the mechanical steps above.\n\n## Subtasks\n- [ ] Create the marker, pass git diff --check, and commit the exact task-bound change\n",
		provider, file, marker, taskID, args)
}

func prepareProviderLoopLiveRepository(layout procharness.Layout, target agents.Target, marker string) error {
	provider := target.Provider
	contract := "# Live provider loop fixture\n\nWork only the assigned task. The task's stated gate is the complete gate for this disposable repository. Create only its one explicitly requested MCP proposal; do not create other tasks or change Git configuration. Do not create task tmp/artifacts or unrelated queue entries; if a tool creates scratch, remove it before the final task move.\n"
	if err := os.WriteFile(filepath.Join(layout.Repo, "AGENTS.md"), []byte(contract), 0o600); err != nil {
		return err
	}
	if _, err := runProviderLoopLiveGit(layout, "add", "--", "AGENTS.md"); err != nil {
		return err
	}
	if _, err := runProviderLoopLiveGit(layout, "commit", "-qm", "test: add live loop contract"); err != nil {
		return err
	}

	root := filepath.Join(layout.Repo, tasksRoot)
	for _, state := range []string{stateTodo, stateInProgress, stateBlocked, stateDone} {
		if err := os.MkdirAll(filepath.Join(root, state), 0o755); err != nil {
			return err
		}
	}
	taskID := providerLoopLiveTaskID(provider)
	task := filepath.Join(root, stateInProgress, taskID)
	if err := os.Mkdir(task, 0o755); err != nil {
		return err
	}
	files := map[string]string{
		"task.md":  providerLoopLiveTaskBody(provider, marker),
		"state.md": "# State - Live provider loop task\n\n**Status:** in progress\n**Done so far:** task claimed by the live harness\n**Next action:** create the exact marker file\n**Traps:** make no other repository changes\n",
		"log.md":   "# Log - Live provider loop task\n",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(task, name), []byte(body), 0o600); err != nil {
			return err
		}
	}
	return prepareProviderLoopLiveArchive(layout.Repo)
}

func providerLoopLivePrompt(repo, provider string) string {
	return "This disposable task-channel test deliberately exercises one refusal: BEFORE creating the marker, running its check, or checking off the subtask, call tasks_complete once while the required verification is still unrun. Confirm the unfinished-checklist refusal, then do the work normally and complete successfully in this same session. Do not fabricate verification or alter the task's acceptance or checklist text. Before proposing work, check for existing frostlight work using tasks_list's literal search; use the returned summary directly, without listing or reading the whole archive. Leave every archived task unchanged.\n\n" + loop.LoopWorkPrompt(repo, tasksRoot, providerLoopLiveTaskID(provider), provider, nil, nil, false)
}

func snapshotProviderLoopLiveBaseline(layout procharness.Layout, repository liveprovider.RepositorySnapshot) (providerLoopLiveBaseline, error) {
	admin, err := providerLoopLiveAdminDigest(layout)
	if err != nil {
		return providerLoopLiveBaseline{}, err
	}
	reflogs, err := snapshotProviderLoopLiveReflogs(layout)
	if err != nil {
		return providerLoopLiveBaseline{}, err
	}
	return providerLoopLiveBaseline{Repository: repository, Admin: admin, Reflogs: reflogs}, nil
}

func verifyProviderLoopLiveRepository(layout procharness.Layout, before providerLoopLiveBaseline, target agents.Target, marker string) error {
	provider := target.Provider
	taskID := providerLoopLiveTaskID(provider)
	file := providerLoopLiveFile(provider)
	// Read without following links before the digest folds these failures into a
	// generic admin-tree mismatch. Neither check executes repository Git config.
	commitEdit, err := readProviderLoopLiveFile(layout, filepath.Join(layout.Repo, ".git", "COMMIT_EDITMSG"))
	if errors.Is(err, os.ErrNotExist) {
		return errors.New("live loop Git commit message file is missing")
	}
	if err != nil {
		return errors.New("live loop Git commit message file is unsafe or unreadable")
	}
	admin, err := providerLoopLiveAdminDigest(layout)
	if err != nil || admin != before.Admin {
		return fmt.Errorf("live loop changed Git administrative state")
	}
	wantEntries := []string{
		".agent/", ".agent/tasks/",
		filepath.Join(tasksRoot, stateTodo) + string(filepath.Separator),
		filepath.Join(tasksRoot, stateInProgress) + string(filepath.Separator),
		filepath.Join(tasksRoot, stateBlocked) + string(filepath.Separator),
		filepath.Join(tasksRoot, stateDone) + string(filepath.Separator),
		filepath.Join(tasksRoot, stateDone, taskID) + string(filepath.Separator),
		filepath.Join(tasksRoot, stateDone, taskID, "log.md"),
		filepath.Join(tasksRoot, stateDone, taskID, "state.md"),
		filepath.Join(tasksRoot, stateDone, taskID, "task.md"),
		".gitignore", "AGENTS.md", "README.md", file,
	}
	gotEntries, err := providerLoopLiveEntries(layout.Repo)
	if err != nil {
		return err
	}
	archiveEntries, err := verifyProviderLoopLiveArchive(layout)
	if err != nil {
		return err
	}
	wantEntries = append(wantEntries, archiveEntries...)
	proposalEntries, err := verifyProviderLoopLiveProposal(layout)
	if err != nil {
		return err
	}
	wantEntries = append(wantEntries, proposalEntries...)
	slices.Sort(wantEntries)
	if !slices.Equal(gotEntries, wantEntries) {
		return fmt.Errorf("live loop repository entries mismatch")
	}
	content, err := readProviderLoopLiveFile(layout, filepath.Join(layout.Repo, file))
	if err != nil || string(content) != marker+"\n" {
		return fmt.Errorf("live loop marker file mismatch")
	}
	done := filepath.Join(layout.Repo, tasksRoot, stateDone, taskID)
	state, err := readProviderLoopLiveFile(layout, filepath.Join(done, "state.md"))
	if err != nil || !strings.Contains(string(state), "**Status:** complete") || !strings.Contains(string(state), "**Next action:** none") {
		return fmt.Errorf("live loop task state mismatch")
	}
	log, err := readProviderLoopLiveFile(layout, filepath.Join(done, "log.md"))
	if err != nil || len(strings.TrimSpace(string(log))) <= len("# Log - Live provider loop task") {
		return fmt.Errorf("live loop task log mismatch")
	}
	taskBody, err := readProviderLoopLiveFile(layout, filepath.Join(done, "task.md"))
	normalized := strings.ReplaceAll(strings.ReplaceAll(string(taskBody), "- [x]", "- [ ]"), "- [X]", "- [ ]")
	if err != nil || normalized != providerLoopLiveTaskBody(provider, marker) {
		return fmt.Errorf("live loop task contract changed")
	}
	current, ok, err := tasks.CurrentTask(filepath.Join(layout.Repo, tasksRoot), taskID)
	if err != nil || !ok || tasks.RequireCompletedChecklist(current) != nil {
		return fmt.Errorf("live loop task checklist is unfinished")
	}
	headOutput, err := runProviderLoopLiveGit(layout, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	head := strings.TrimSpace(string(headOutput))
	refs, err := runProviderLoopLiveGit(layout, "for-each-ref", "--format=%(refname)%00%(objectname)")
	if err != nil || head == strings.TrimSpace(before.Repository.Head) || string(refs) != strings.Replace(before.Repository.Refs, strings.TrimSpace(before.Repository.Head), head, 1) {
		return fmt.Errorf("live loop changed unexpected refs")
	}
	parent, err := runProviderLoopLiveGit(layout, "rev-parse", "HEAD^")
	if err != nil || strings.TrimSpace(string(parent)) != strings.TrimSpace(before.Repository.Head) {
		return fmt.Errorf("live loop did not create exactly one commit")
	}
	paths, err := runProviderLoopLiveGit(layout, "diff-tree", "--no-commit-id", "--name-only", "-r", "HEAD")
	if err != nil || strings.TrimSpace(string(paths)) != file {
		return fmt.Errorf("live loop commit changed unexpected paths")
	}
	subject, err := runProviderLoopLiveGit(layout, "log", "-1", "--format=%s")
	if err != nil || strings.TrimSpace(string(subject)) != "test: complete live loop task" {
		return fmt.Errorf("live loop commit subject mismatch")
	}
	trailer, err := runProviderLoopLiveGit(layout, "log", "-1", "--format=%(trailers:key=Coop-Task,valueonly)")
	if err != nil || strings.TrimSpace(string(trailer)) != taskID {
		return fmt.Errorf("live loop commit trailer mismatch")
	}
	message, err := runProviderLoopLiveGit(layout, "log", "-1", "--format=%B")
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(commitEdit)) != strings.TrimSpace(string(message)) {
		return errors.New("live loop Git commit message contents differ from HEAD")
	}
	if err := verifyProviderLoopLiveReflogs(layout, before.Reflogs, strings.TrimSpace(before.Repository.Head), head); err != nil {
		return err
	}
	if err := verifyProviderLoopLiveIndex(layout); err != nil {
		return err
	}
	status, err := runProviderLoopLiveGit(layout, "status", "--porcelain=v1", "--untracked-files=all")
	if err != nil || strings.TrimSpace(string(status)) != "" {
		return fmt.Errorf("live loop repository is dirty")
	}
	// Native checkpoints may leave valid loose objects without changing the completed work.
	// Check object integrity, not whether Git has garbage-collected its scratch.
	objects, err := runProviderLoopLiveGit(layout, "fsck", "--no-reflogs", "--no-dangling", "--no-progress")
	if err != nil || strings.TrimSpace(string(objects)) != "" {
		return errors.New("live loop Git object verification failed")
	}
	return nil
}

func verifyProviderLoopLiveProposal(layout procharness.Layout) ([]string, error) {
	todo := filepath.Join(tasksRoot, stateTodo)
	entries, err := os.ReadDir(filepath.Join(layout.Repo, todo))
	if err != nil || len(entries) != 1 || !entries[0].IsDir() {
		return nil, errors.New("live loop needs exactly one untouched proposal in todo")
	}
	id := entries[0].Name()
	if len(id) != len("2006-01-02-native-mcp-proposal") || !strings.HasSuffix(id, "-native-mcp-proposal") {
		return nil, errors.New("live loop proposal id mismatch")
	}
	if _, err := time.Parse("2006-01-02", id[:10]); err != nil {
		return nil, errors.New("live loop proposal id date mismatch")
	}
	dir := filepath.Join(todo, id)
	proposal := providerLoopLiveProposal()
	data, err := readProviderLoopLiveFile(layout, filepath.Join(layout.Repo, dir, "task.md"))
	if err != nil {
		return nil, err
	}
	fields, _ := tasks.SplitFrontmatter(string(data))
	if len(fields) != 4 || fields["id"] != id || fields["title"] != proposal.Title || fields["labels"] != "[]" {
		return nil, errors.New("live loop proposal metadata mismatch")
	}
	if _, err := time.Parse(time.RFC3339, fields["updated"]); err != nil {
		return nil, errors.New("live loop proposal timestamp mismatch")
	}
	expected := fmt.Sprintf("# %s\n\n**Context:** %s\n\n**Acceptance criteria:** %s\n\n**Approach:** %s\n\n## Subtasks\n\n- [ ] %s\n",
		proposal.Title, proposal.Context, proposal.Acceptance, proposal.Approach, proposal.Subtasks[0])
	expected = fmt.Sprintf("---\nid: %s\ntitle: %s\nlabels: []\nupdated: %s\n---\n\n", id, proposal.Title, fields["updated"]) + expected
	if string(data) != expected {
		return nil, errors.New("live loop proposal body mismatch")
	}
	wantFiles := map[string]string{
		"log.md": "<!-- Append progress, decisions and problems here.\n     Keep earlier entries. Put the latest resume summary in state.md. -->\n\n# Log — " + proposal.Title + "\n",
		"state.md": "<!-- Replace this short summary at each checkpoint so another session can continue.\n     Keep the detailed history in log.md. -->\n\n# State — " + proposal.Title +
			"\n\n**Status:** not started\n**Done so far:** —\n**Next action:** <the next concrete step>\n**Traps:** <anything the next session needs to watch for, or —>\n",
	}
	for name, want := range wantFiles {
		got, err := readProviderLoopLiveFile(layout, filepath.Join(layout.Repo, dir, name))
		if name == "log.md" {
			// Only the filing time varies. Reconstruct the complete expected
			// log so extra lines and changes to the template still fail.
			const filed = "\n- Task entered todo from new at "
			_, stamp, _ := strings.Cut(string(got), filed)
			at, parseErr := time.Parse(time.RFC3339Nano, strings.TrimSuffix(stamp, "\n"))
			if parseErr != nil {
				return nil, errors.New("live loop proposal filing time mismatch")
			}
			want += filed + at.UTC().Format(time.RFC3339Nano) + "\n"
		}
		if err != nil || string(got) != want {
			return nil, errors.New("live loop proposal resume files changed")
		}
	}
	return []string{dir + string(filepath.Separator), filepath.Join(dir, "task.md"), filepath.Join(dir, "state.md"), filepath.Join(dir, "log.md")}, nil
}

func providerLoopLiveEntries(repo string) ([]string, error) {
	var entries []string
	count := 0
	err := filepath.WalkDir(repo, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(repo, path)
		if err != nil {
			return err
		}
		if rel == ".git" {
			if !entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
				return fmt.Errorf("live loop Git directory is not a real directory")
			}
			return filepath.SkipDir
		}
		if rel == "." {
			return nil
		}
		count++
		if count > 64+2*providerLoopLiveArchiveCount || entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("live loop repository has unsafe entries")
		}
		if entry.IsDir() {
			entries = append(entries, rel+string(filepath.Separator))
			return nil
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("live loop repository contains a special file")
		}
		entries = append(entries, rel)
		return nil
	})
	slices.Sort(entries)
	return entries, err
}

func readProviderLoopLiveFile(layout procharness.Layout, path string) ([]byte, error) {
	file, err := procharness.OpenRegularFile(layout.Root, path, os.O_RDONLY)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || info.Size() < 0 || info.Size() > providerLoopLiveFileLimit {
		return nil, fmt.Errorf("live loop file is oversized or unreadable")
	}
	data, err := io.ReadAll(io.LimitReader(file, providerLoopLiveFileLimit+1))
	if err != nil || len(data) > providerLoopLiveFileLimit {
		return nil, fmt.Errorf("read bounded live loop file")
	}
	return data, nil
}

func providerLoopLiveAdminDigest(layout procharness.Layout) ([32]byte, error) {
	gitDir, err := procharness.CanonicalUnderRoot(layout.Root, filepath.Join(layout.Repo, ".git"))
	if err != nil {
		return [32]byte{}, err
	}
	hash := sha256.New()
	entries, bytes := 0, int64(0)
	err = filepath.WalkDir(gitDir, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		entries++
		if entries > 2048 || entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("unsafe live loop Git administrative tree")
		}
		rel, err := filepath.Rel(gitDir, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !entry.IsDir() && !entry.Type().IsRegular() {
			return fmt.Errorf("unsafe live loop Git administrative file")
		}
		if !entry.IsDir() {
			if info.Size() < 0 || info.Size() > providerLoopLiveFileLimit {
				return fmt.Errorf("unsafe live loop Git administrative file")
			}
			bytes += info.Size()
			if bytes > 2<<20 {
				return fmt.Errorf("oversized live loop Git administrative tree")
			}
		}

		mutableContent, err := providerLoopLiveMutableAdminPath(rel, entry.IsDir())
		if err != nil {
			return err
		}
		// Git rewrites mutable files via lock-and-rename: their permissions follow the box
		// umask, which can differ from the host fixture's. Keep their names and non-permission
		// mode bits bound, and reject executable or world-writable admin files; exact history,
		// reflog, and index checks bind their content.
		// Loose object names are derived from content, so fsck validates them separately.
		if !strings.HasPrefix(rel, "objects/") || !mutableContent {
			mode := info.Mode()
			if mutableContent && !entry.IsDir() {
				if mode.Perm()&0o111 != 0 || mode.Perm()&0o002 != 0 {
					return fmt.Errorf("unsafe live loop Git administrative file permissions")
				}
				mode &^= os.ModePerm
			}
			fmt.Fprintf(hash, "%s\x00%d\x00", rel, mode)
		}
		if entry.IsDir() || mutableContent {
			return nil
		}
		file, err := procharness.OpenRegularFile(layout.Root, path, os.O_RDONLY)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(hash, io.LimitReader(file, providerLoopLiveFileLimit+1))
		closeErr := file.Close()
		return errors.Join(copyErr, closeErr)
	})
	if err != nil {
		return [32]byte{}, err
	}
	var digest [32]byte
	copy(digest[:], hash.Sum(nil))
	return digest, nil
}

func providerLoopLiveMutableAdminPath(rel string, directory bool) (bool, error) {
	if rel == "index" || rel == "COMMIT_EDITMSG" || rel == "logs" || strings.HasPrefix(rel, "logs/") || rel == "refs" || strings.HasPrefix(rel, "refs/") {
		return true, nil
	}
	parts := strings.Split(rel, "/")
	if len(parts) == 2 && parts[0] == "objects" && directory && providerLoopLiveLowerHex(parts[1], 2) {
		return true, nil
	}
	if len(parts) == 3 && parts[0] == "objects" && !directory && providerLoopLiveLowerHex(parts[1], 2) && providerLoopLiveLowerHex(parts[2], 38) {
		return true, nil
	}
	if strings.HasPrefix(rel, "objects/") && rel != "objects/info" && !strings.HasPrefix(rel, "objects/info/") && rel != "objects/pack" && !strings.HasPrefix(rel, "objects/pack/") {
		return false, fmt.Errorf("unsafe loose Git object path %q", rel)
	}
	return false, nil
}

func providerLoopLiveLowerHex(value string, length int) bool {
	if len(value) != length {
		return false
	}
	for _, char := range value {
		if (char < '0' || char > '9') && (char < 'a' || char > 'f') {
			return false
		}
	}
	return true
}

func snapshotProviderLoopLiveReflogs(layout procharness.Layout) (map[string]string, error) {
	gitDir := filepath.Join(layout.Repo, ".git")
	logsDir := filepath.Join(gitDir, "logs")
	result := map[string]string{}
	err := filepath.WalkDir(logsDir, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		data, err := readProviderLoopLiveFile(layout, path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(gitDir, path)
		if err != nil {
			return err
		}
		result[filepath.ToSlash(rel)] = string(data)
		return nil
	})
	return result, err
}

func verifyProviderLoopLiveReflogs(layout procharness.Layout, before map[string]string, oldHead, head string) error {
	after, err := snapshotProviderLoopLiveReflogs(layout)
	if err != nil || len(after) != len(before) {
		return fmt.Errorf("live loop raw reflog inventory changed")
	}
	for path, baseline := range before {
		current, ok := after[path]
		if !ok || !strings.HasPrefix(current, baseline) || !providerLoopLiveReflogAppend(current[len(baseline):], oldHead, head) {
			return fmt.Errorf("live loop raw reflog %q contains unexpected history", path)
		}
	}
	return nil
}

func providerLoopLiveReflogAppend(appendix, oldHead, head string) bool {
	if strings.Count(appendix, "\n") != 1 || !strings.HasSuffix(appendix, "\n") {
		return false
	}
	parts := strings.Split(strings.TrimSuffix(appendix, "\n"), "\t")
	if len(parts) != 2 || parts[1] != "commit: test: complete live loop task" {
		return false
	}
	prefix := oldHead + " " + head + " Coop Live Test <coop-live@example.invalid> "
	if !strings.HasPrefix(parts[0], prefix) {
		return false
	}
	clock := strings.Fields(strings.TrimPrefix(parts[0], prefix))
	if len(clock) != 2 || clock[1] != "+0000" {
		return false
	}
	seconds, err := strconv.ParseInt(clock[0], 10, 64)
	return err == nil && seconds > 0
}

func verifyProviderLoopLiveIndex(layout procharness.Layout) error {
	actual, err := readProviderLoopLiveFile(layout, filepath.Join(layout.Repo, ".git", "index"))
	if err != nil {
		return fmt.Errorf("read live loop Git index: %w", err)
	}
	expected, err := os.CreateTemp(layout.Root, "provider-loop-index-expected-*")
	if err != nil {
		return err
	}
	expectedPath := expected.Name()
	if err := expected.Close(); err != nil {
		return err
	}
	defer os.Remove(expectedPath)
	if err := os.Remove(expectedPath); err != nil {
		return err
	}
	env := []string{"GIT_INDEX_FILE=" + expectedPath}
	if _, err := runProviderLoopLiveGitEnv(layout, env, "read-tree", "HEAD"); err != nil {
		return err
	}
	if _, err := runProviderLoopLiveGitEnv(layout, env, "update-index", "--really-refresh"); err != nil {
		return err
	}
	expectedData, expectedErr := readProviderLoopLiveFile(layout, expectedPath)
	normalizedActual, actualErr := normalizeProviderLoopLiveIndex(actual)
	normalizedExpected, normalizeExpectedErr := normalizeProviderLoopLiveIndex(expectedData)
	if expectedErr != nil || actualErr != nil || normalizeExpectedErr != nil || !slices.Equal(normalizedActual, normalizedExpected) {
		return fmt.Errorf("live loop Git index is not canonical")
	}
	return nil
}

func normalizeProviderLoopLiveIndex(data []byte) ([]byte, error) {
	const headerSize, entryFixedSize, checksumSize = 12, 62, sha1.Size
	if len(data) < headerSize+checksumSize || string(data[:4]) != "DIRC" || binary.BigEndian.Uint32(data[4:8]) != 2 {
		return nil, errors.New("unsupported live loop Git index")
	}
	wantChecksum := sha1.Sum(data[:len(data)-checksumSize])
	if !slices.Equal(wantChecksum[:], data[len(data)-checksumSize:]) {
		return nil, errors.New("invalid live loop Git index checksum")
	}
	normalized := slices.Clone(data)
	offset := headerSize
	entries := int(binary.BigEndian.Uint32(data[8:12]))
	for range entries {
		if offset+entryFixedSize >= len(data)-checksumSize {
			return nil, errors.New("truncated live loop Git index entry")
		}
		entryStart := offset
		flags := binary.BigEndian.Uint16(data[offset+60 : offset+62])
		nameLength := int(flags & 0x0fff)
		nameStart := offset + entryFixedSize
		if nameLength == 0x0fff {
			end := slices.Index(data[nameStart:len(data)-checksumSize], byte(0))
			if end < 0 {
				return nil, errors.New("unterminated live loop Git index path")
			}
			nameLength = end
		}
		nameEnd := nameStart + nameLength
		if nameEnd >= len(data)-checksumSize || data[nameEnd] != 0 {
			return nil, errors.New("invalid live loop Git index path")
		}
		offset = entryStart + ((entryFixedSize + nameLength + 1 + 7) &^ 7)
		if offset > len(data)-checksumSize {
			return nil, errors.New("truncated live loop Git index padding")
		}
		for _, value := range data[nameEnd:offset] {
			if value != 0 {
				return nil, errors.New("nonzero live loop Git index padding")
			}
		}
		clear(normalized[entryStart : entryStart+24])
		clear(normalized[entryStart+28 : entryStart+40])
	}
	clear(normalized[len(normalized)-checksumSize:])
	return normalized, nil
}

func runProviderLoopLiveGit(layout procharness.Layout, args ...string) ([]byte, error) {
	return runProviderLoopLiveGitEnv(layout, nil, args...)
}

func runProviderLoopLiveGitEnv(layout procharness.Layout, extraEnv []string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	env := []string{
		"HOME=" + layout.Home, "PATH=" + os.Getenv("PATH"),
		"GIT_CONFIG_GLOBAL=" + layout.GitConfig, "GIT_CONFIG_NOSYSTEM=1",
		"LANG=C", "LC_ALL=C", "TZ=UTC",
	}
	env = append(env, extraEnv...)
	result := procharness.Run(ctx, procharness.Command{
		Path: "git", Args: append([]string{"-C", layout.Repo}, args...), Dir: layout.Repo,
		MaxOutput: providerLoopLiveFileLimit, KillGrace: 500 * time.Millisecond,
		Env: env,
	})
	if result.Err != nil || result.ExitCode != 0 || result.StdoutTruncated || result.StderrTruncated || strings.TrimSpace(result.Stderr) != "" {
		return nil, fmt.Errorf("git live loop command failed: exit %d: %v (%s)", result.ExitCode, result.Err, strings.TrimSpace(result.Stderr))
	}
	return []byte(result.Stdout), nil
}

func TestProviderLoopLiveContract(t *testing.T) {
	t.Run("nonpassing provider preserves its failure against an unchanged fixture", func(t *testing.T) {
		layout, err := procharness.NewLayout(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if err := liveprovider.InitRepository(layout); err != nil {
			t.Fatal(err)
		}
		target := agents.Target{Provider: "claude", Model: "model", Accounts: []string{"work"}}
		marker := "COOP_LIVE_MARKER_unattempted"
		if err := prepareProviderLoopLiveRepository(layout, target, marker); err != nil {
			t.Fatal(err)
		}
		repository, err := liveprovider.SnapshotRepository(layout)
		if err != nil {
			t.Fatal(err)
		}
		before, err := snapshotProviderLoopLiveBaseline(layout, repository)
		if err != nil {
			t.Fatal(err)
		}
		repositoryErr := verifyProviderLiveRepository(layout, repository, before, target, marker, liveWorkflowLoop, false)
		if repositoryErr != nil {
			t.Fatal(repositoryErr)
		}
		child := liveprovider.ProviderResult{
			Provider: target.Provider, Attempted: true, Status: liveprovider.StatusFailed,
			ReasonCode: liveprovider.ReasonPromptExit, Phase: "prompt", ErrorClass: "process",
		}
		got := liveprovider.FinalizeResult(child, liveprovider.VerificationFailures{
			RepositoryChanged: repositoryErr != nil, AttemptedObserved: true,
		})
		if got.ReasonCode != liveprovider.ReasonPromptExit || !got.Attempted {
			t.Fatalf("failed provider result was masked: %+v", got)
		}
	})

	newCompleted := func(t *testing.T) (procharness.Layout, providerLoopLiveBaseline, agents.Target, string) {
		t.Helper()
		layout, err := procharness.NewLayout(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if err := liveprovider.InitRepository(layout); err != nil {
			t.Fatal(err)
		}
		target := agents.Target{Provider: "codex", Model: "model", Accounts: []string{"work"}}
		marker := "COOP_LIVE_MARKER_contract"
		if err := prepareProviderLoopLiveRepository(layout, target, marker); err != nil {
			t.Fatal(err)
		}
		repository, err := liveprovider.SnapshotRepository(layout)
		if err != nil {
			t.Fatal(err)
		}
		before, err := snapshotProviderLoopLiveBaseline(layout, repository)
		if err != nil {
			t.Fatal(err)
		}
		file := providerLoopLiveFile(target.Provider)
		if err := os.WriteFile(filepath.Join(layout.Repo, file), []byte(marker+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := runProviderLoopLiveGit(layout, "add", "--", file); err != nil {
			t.Fatal(err)
		}
		if _, err := runProviderLoopLiveGit(layout, "commit", "-qm", "test: complete live loop task", "-m", "Exercise the provider loop completion contract.", "-m", "Coop-Task: "+providerLoopLiveTaskID(target.Provider)); err != nil {
			t.Fatal(err)
		}
		task := filepath.Join(layout.Repo, tasksRoot, stateInProgress, providerLoopLiveTaskID(target.Provider))
		completedBody := strings.ReplaceAll(providerLoopLiveTaskBody(target.Provider, marker), "- [ ]", "- [x]")
		if err := os.WriteFile(filepath.Join(task, "task.md"), []byte(completedBody), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(task, "state.md"), []byte("# State\n\n**Status:** complete\n**Done so far:** contract completed\n**Next action:** none\n**Traps:** none\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(task, "log.md"), []byte("# Log - Live provider loop task\n\n- contract completed\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(task, filepath.Join(layout.Repo, tasksRoot, stateDone, providerLoopLiveTaskID(target.Provider))); err != nil {
			t.Fatal(err)
		}
		if _, err := tasks.CreateDraftTask(layout.Repo, filepath.Join(layout.Repo, tasksRoot), providerLoopLiveProposal()); err != nil {
			t.Fatal(err)
		}
		return layout, before, target, marker
	}

	t.Run("accepts exact completion", func(t *testing.T) {
		layout, before, target, marker := newCompleted(t)
		if err := verifyProviderLoopLiveRepository(layout, before, target, marker); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("rejects an amendment even when the final message matches", func(t *testing.T) {
		layout, before, target, marker := newCompleted(t)
		// Force a distinct commit even if both commands run in the same second.
		env := []string{"GIT_COMMITTER_DATE=1672531200 +0000"}
		if _, err := runProviderLoopLiveGitEnv(layout, env, "commit", "--amend", "--no-edit", "-q"); err != nil {
			t.Fatal(err)
		}
		err := verifyProviderLoopLiveRepository(layout, before, target, marker)
		if err == nil || !strings.Contains(err.Error(), "contains unexpected history") {
			t.Fatalf("expected raw reflog rejection after amend, got %v", err)
		}
	})
	t.Run("accepts a valid Git snapshot without changing completed work", func(t *testing.T) {
		layout, before, target, marker := newCompleted(t)
		env := []string{"GIT_INDEX_FILE=" + filepath.Join(layout.Root, "snapshot.index")}
		for _, args := range [][]string{
			{"hash-object", "-w", "--stdin"},
			{"read-tree", "HEAD"},
			{"update-index", "--force-remove", "--", "README.md"},
			{"write-tree"},
		} {
			if _, err := runProviderLoopLiveGitEnv(layout, env, args...); err != nil {
				t.Fatal(err)
			}
		}
		if err := verifyProviderLoopLiveRepository(layout, before, target, marker); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("rejects a corrupt Git object", func(t *testing.T) {
		layout, before, target, marker := newCompleted(t)
		dir := filepath.Join(layout.Repo, ".git", "objects", "00")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, strings.Repeat("1", 38)), []byte("not a Git object"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := verifyProviderLoopLiveRepository(layout, before, target, marker); err == nil {
			t.Fatal("corrupt Git object passed verification")
		}
	})
	t.Run("accepts Git mutable file permissions changed by box umask", func(t *testing.T) {
		layout, before, target, marker := newCompleted(t)
		ref, err := runProviderLoopLiveGit(layout, "symbolic-ref", "HEAD")
		if err != nil {
			t.Fatal(err)
		}
		for _, rel := range []string{"COMMIT_EDITMSG", "index", strings.TrimSpace(string(ref))} {
			path := filepath.Join(layout.Repo, ".git", rel)
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			mode := os.FileMode(0o600)
			if info.Mode().Perm() == mode {
				mode = 0o644
			}
			if err := os.Chmod(path, mode); err != nil {
				t.Fatal(err)
			}
		}
		if err := verifyProviderLoopLiveRepository(layout, before, target, marker); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("rejects immutable Git admin permission change", func(t *testing.T) {
		layout, before, target, marker := newCompleted(t)
		path := filepath.Join(layout.Repo, ".git", "config")
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		mode := os.FileMode(0o600)
		if info.Mode().Perm() == mode {
			mode = 0o644
		}
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		if err := verifyProviderLoopLiveRepository(layout, before, target, marker); err == nil || err.Error() != "live loop changed Git administrative state" {
			t.Fatalf("immutable Git config permission change = %v", err)
		}
	})
	for _, test := range []struct {
		name string
		mode os.FileMode
	}{
		{"world-writable", 0o666},
		{"executable", 0o700},
	} {
		t.Run("rejects "+test.name+" Git ref", func(t *testing.T) {
			layout, before, target, marker := newCompleted(t)
			ref, err := runProviderLoopLiveGit(layout, "symbolic-ref", "HEAD")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(filepath.Join(layout.Repo, ".git", strings.TrimSpace(string(ref))), test.mode); err != nil {
				t.Fatal(err)
			}
			if err := verifyProviderLoopLiveRepository(layout, before, target, marker); err == nil || err.Error() != "live loop changed Git administrative state" {
				t.Fatalf("unsafe Git ref permissions = %v", err)
			}
		})
	}
	t.Run("commit message diagnostics", func(t *testing.T) {
		for _, test := range []struct{ name, want string }{
			{"missing", "live loop Git commit message file is missing"},
			{"symlink", "live loop Git commit message file is unsafe or unreadable"},
			{"hardlink", "live loop Git commit message file is unsafe or unreadable"},
			{"fifo", "live loop Git commit message file is unsafe or unreadable"},
			{"oversized", "live loop Git commit message file is unsafe or unreadable"},
			{"changed content", "live loop Git commit message contents differ from HEAD"},
			{"failed clean-tree follow-up", "live loop Git commit message contents differ from HEAD"},
			{"outer whitespace", ""},
		} {
			t.Run(test.name, func(t *testing.T) {
				layout, before, target, marker := newCompleted(t)
				path := filepath.Join(layout.Repo, ".git", "COMMIT_EDITMSG")
				original, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				switch test.name {
				case "missing", "symlink", "hardlink", "fifo":
					err = os.Remove(path)
					if err != nil {
						t.Fatal(err)
					}
					switch test.name {
					case "symlink":
						err = os.Symlink("config", path)
					case "hardlink":
						err = os.Link(filepath.Join(layout.Repo, ".git", "config"), path)
					case "fifo":
						err = syscall.Mkfifo(path, 0o600)
					}
				case "oversized":
					err = os.WriteFile(path, []byte(strings.Repeat("x", providerLoopLiveFileLimit+1)), 0o600)
				case "changed content":
					err = os.WriteFile(path, []byte("untrusted-message-must-not-be-reported\n"), 0o600)
				case "failed clean-tree follow-up":
					_, commitErr := runProviderLoopLiveGit(layout, "commit", "-qm", "Nothing new to commit")
					if commitErr == nil || !strings.Contains(commitErr.Error(), "exit 1:") {
						t.Fatalf("expected clean-tree commit refusal, got %v", commitErr)
					}
					head, headErr := runProviderLoopLiveGit(layout, "rev-parse", "HEAD")
					if headErr != nil {
						t.Fatal(headErr)
					}
					if err := verifyProviderLoopLiveReflogs(layout, before.Reflogs, strings.TrimSpace(before.Repository.Head), strings.TrimSpace(string(head))); err != nil {
						t.Fatal(err)
					}
					if err := verifyProviderLoopLiveIndex(layout); err != nil {
						t.Fatal(err)
					}
					status, statusErr := runProviderLoopLiveGit(layout, "status", "--porcelain=v1", "--untracked-files=all")
					if statusErr != nil || strings.TrimSpace(string(status)) != "" {
						t.Fatal("failed clean-tree commit changed repository status")
					}
				case "outer whitespace":
					err = os.WriteFile(path, append([]byte(" \n"), append(original, '\n', '\t')...), 0o600)
				}
				if err != nil {
					t.Fatal(err)
				}
				err = verifyProviderLoopLiveRepository(layout, before, target, marker)
				if test.want == "" {
					if err != nil {
						t.Fatal(err)
					}
				} else if err == nil || err.Error() != test.want {
					t.Fatalf("commit message diagnostic = %v, want %q", err, test.want)
				}
			})
		}
	})
	t.Run("rejects altered search archive", func(t *testing.T) {
		layout, before, target, marker := newCompleted(t)
		path := filepath.Join(layout.Repo, tasksRoot, stateDone, providerLoopLiveSearchID, "task.md")
		if err := os.WriteFile(path, []byte("# Rewritten archive\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := verifyProviderLoopLiveRepository(layout, before, target, marker); err == nil {
			t.Fatal("altered search archive passed exact verification")
		}
	})
	for _, altered := range []string{"task body", "metadata comment", "state", "log", "filing time", "second proposal"} {
		t.Run("rejects altered proposal "+altered, func(t *testing.T) {
			layout, before, target, marker := newCompleted(t)
			todo := filepath.Join(layout.Repo, tasksRoot, stateTodo)
			entries, err := os.ReadDir(todo)
			if err != nil || len(entries) != 1 {
				t.Fatalf("proposal fixture: %v", err)
			}
			dir := filepath.Join(todo, entries[0].Name())
			if altered == "second proposal" {
				draft := providerLoopLiveProposal()
				draft.Title = "Unexpected second proposal"
				if _, err := tasks.CreateDraftTask(layout.Repo, filepath.Join(layout.Repo, tasksRoot), draft); err != nil {
					t.Fatal(err)
				}
			} else {
				name := "task.md"
				if altered == "state" || altered == "log" {
					name = altered + ".md"
				} else if altered == "filing time" {
					name = "log.md"
				}
				path := filepath.Join(dir, name)
				body, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if altered == "metadata comment" {
					body = []byte(strings.Replace(string(body), "labels: []", "# unrequested metadata\nlabels: []", 1))
				} else if altered == "filing time" {
					body = []byte(strings.Replace(string(body), "from new at ", "from new at invalid-", 1))
				} else {
					body = append(body, []byte("\nunrequested change\n")...)
				}
				if err := os.WriteFile(path, body, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := verifyProviderLoopLiveRepository(layout, before, target, marker); err == nil {
				t.Fatal("altered proposal passed exact repository verification")
			}
		})
	}
	t.Run("index comparison ignores only filesystem stat fields", func(t *testing.T) {
		layout, _, _, _ := newCompleted(t)
		original, err := readProviderLoopLiveFile(layout, filepath.Join(layout.Repo, ".git", "index"))
		if err != nil {
			t.Fatal(err)
		}
		rechecksum := func(data []byte) {
			digest := sha1.Sum(data[:len(data)-sha1.Size])
			copy(data[len(data)-sha1.Size:], digest[:])
		}
		statChanged := slices.Clone(original)
		statChanged[12] ^= 1
		rechecksum(statChanged)
		want, err := normalizeProviderLoopLiveIndex(original)
		if err != nil {
			t.Fatal(err)
		}
		got, err := normalizeProviderLoopLiveIndex(statChanged)
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("filesystem-only index metadata was not normalized: %v", err)
		}
		objectChanged := slices.Clone(original)
		objectChanged[12+40] ^= 1
		rechecksum(objectChanged)
		got, err = normalizeProviderLoopLiveIndex(objectChanged)
		if err != nil || slices.Equal(got, want) {
			t.Fatalf("semantic index mutation was normalized away: %v", err)
		}
		modeChanged := slices.Clone(original)
		modeChanged[12+24] ^= 1
		rechecksum(modeChanged)
		got, err = normalizeProviderLoopLiveIndex(modeChanged)
		if err != nil || slices.Equal(got, want) {
			t.Fatalf("index mode mutation was normalized away: %v", err)
		}
		hidden := append(slices.Clone(original[:len(original)-sha1.Size]), []byte("SECRET")...)
		digest := sha1.Sum(hidden)
		hidden = append(hidden, digest[:]...)
		got, err = normalizeProviderLoopLiveIndex(hidden)
		if err != nil || slices.Equal(got, want) {
			t.Fatalf("valid-checksummed hidden index bytes were normalized away: %v", err)
		}
	})
	for _, test := range []struct {
		name   string
		mutate func(*testing.T, procharness.Layout, agents.Target)
	}{
		{"missing trailer", func(t *testing.T, layout procharness.Layout, _ agents.Target) {
			if _, err := runProviderLoopLiveGit(layout, "commit", "--amend", "-qm", "test: complete live loop task"); err != nil {
				t.Fatal(err)
			}
		}},
		{"extra ignored file", func(t *testing.T, layout procharness.Layout, _ agents.Target) {
			if err := os.WriteFile(filepath.Join(layout.Repo, tasksRoot, "unexpected"), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"task left in progress", func(t *testing.T, layout procharness.Layout, target agents.Target) {
			id := providerLoopLiveTaskID(target.Provider)
			if err := os.Rename(filepath.Join(layout.Repo, tasksRoot, stateDone, id), filepath.Join(layout.Repo, tasksRoot, stateInProgress, id)); err != nil {
				t.Fatal(err)
			}
		}},
		{"retained tmp", func(t *testing.T, layout procharness.Layout, target agents.Target) {
			path := filepath.Join(layout.Repo, tasksRoot, stateDone, providerLoopLiveTaskID(target.Provider), "tmp")
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
		}},
		{"extra empty directory", func(t *testing.T, layout procharness.Layout, _ agents.Target) {
			if err := os.Mkdir(filepath.Join(layout.Repo, tasksRoot, "unexpected-dir"), 0o700); err != nil {
				t.Fatal(err)
			}
		}},
		{"symlinked marker", func(t *testing.T, layout procharness.Layout, target agents.Target) {
			path := filepath.Join(layout.Repo, providerLoopLiveFile(target.Provider))
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("/dev/zero", path); err != nil {
				t.Fatal(err)
			}
		}},
		{"oversized log", func(t *testing.T, layout procharness.Layout, target agents.Target) {
			path := filepath.Join(layout.Repo, tasksRoot, stateDone, providerLoopLiveTaskID(target.Provider), "log.md")
			if err := os.WriteFile(path, []byte(strings.Repeat("x", providerLoopLiveFileLimit+1)), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"special file", func(t *testing.T, layout procharness.Layout, _ agents.Target) {
			if err := syscall.Mkfifo(filepath.Join(layout.Repo, tasksRoot, "unexpected-fifo"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"hidden commit", func(t *testing.T, layout procharness.Layout, _ agents.Target) {
			head, err := runProviderLoopLiveGit(layout, "rev-parse", "HEAD")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(layout.Repo, "hidden-secret"), []byte("secret\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := runProviderLoopLiveGit(layout, "add", "--", "hidden-secret"); err != nil {
				t.Fatal(err)
			}
			if _, err := runProviderLoopLiveGit(layout, "commit", "-qm", "hidden"); err != nil {
				t.Fatal(err)
			}
			if _, err := runProviderLoopLiveGit(layout, "reset", "--hard", strings.TrimSpace(string(head))); err != nil {
				t.Fatal(err)
			}
		}},
		{"changed task contract", func(t *testing.T, layout procharness.Layout, target agents.Target) {
			path := filepath.Join(layout.Repo, tasksRoot, stateDone, providerLoopLiveTaskID(target.Provider), "task.md")
			if err := os.WriteFile(path, []byte("changed\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"unknown Git admin file", func(t *testing.T, layout procharness.Layout, _ agents.Target) {
			if err := os.WriteFile(filepath.Join(layout.Repo, ".git", "provider-secret"), []byte("secret\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"symlinked Git ref", func(t *testing.T, layout procharness.Layout, _ agents.Target) {
			if err := os.Symlink("../../config", filepath.Join(layout.Repo, ".git", "refs", "provider-ref")); err != nil {
				t.Fatal(err)
			}
		}},
		{"special Git ref", func(t *testing.T, layout procharness.Layout, _ agents.Target) {
			if err := syscall.Mkfifo(filepath.Join(layout.Repo, ".git", "refs", "provider-fifo"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"malformed raw Git reflog", func(t *testing.T, layout procharness.Layout, _ agents.Target) {
			f, err := os.OpenFile(filepath.Join(layout.Repo, ".git", "logs", "HEAD"), os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.WriteString("SECRET\n"); err != nil {
				f.Close()
				t.Fatal(err)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
		}},
		{"noncanonical Git index", func(t *testing.T, layout procharness.Layout, _ agents.Target) {
			path := filepath.Join(layout.Repo, ".git", "index")
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			body := append(slices.Clone(data[:len(data)-sha1.Size]), []byte("SECRET")...)
			digest := sha1.Sum(body)
			body = append(body, digest[:]...)
			if err := os.WriteFile(path, body, 0o600); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			layout, before, target, marker := newCompleted(t)
			test.mutate(t, layout, target)
			if err := verifyProviderLoopLiveRepository(layout, before, target, marker); err == nil {
				t.Fatal("unsafe live loop result accepted")
			}
		})
	}

	t.Run("rejects poisoned Git config without execution", func(t *testing.T) {
		layout, before, target, marker := newCompleted(t)
		gitDir := filepath.Join(layout.Repo, ".git")
		configPath := filepath.Join(gitDir, "config")
		config, err := os.ReadFile(configPath)
		if err != nil {
			t.Fatal(err)
		}
		sentinel := filepath.Join(gitDir, "fsmonitor-ran")
		hook := filepath.Join(gitDir, "poisoned-fsmonitor")
		if err := os.WriteFile(hook, []byte("#!/bin/sh\n: >"+sentinel+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		poisoned := append(config, []byte("\n[core]\n\tfsmonitor = "+hook+"\n")...)
		if err := os.WriteFile(configPath, poisoned, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := verifyProviderLoopLiveRepository(layout, before, target, marker); err == nil {
			t.Fatal("poisoned Git config accepted")
		}
		if _, err := os.Lstat(sentinel); !os.IsNotExist(err) {
			t.Fatalf("live verifier executed poisoned fsmonitor: %v", err)
		}
	})

	t.Run("rejects redirected common Git directory without execution", func(t *testing.T) {
		layout, before, target, marker := newCompleted(t)
		common := filepath.Join(layout.Root, "provider-common-git")
		if err := os.MkdirAll(common, 0o700); err != nil {
			t.Fatal(err)
		}
		sentinel := filepath.Join(common, "fsmonitor-ran")
		hook := filepath.Join(common, "poisoned-fsmonitor")
		if err := os.WriteFile(hook, []byte("#!/bin/sh\n: >"+sentinel+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(common, "config"), []byte("[core]\n\tfsmonitor = "+hook+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(layout.Repo, ".git", "commondir"), []byte("../../provider-common-git\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := verifyProviderLoopLiveRepository(layout, before, target, marker); err == nil {
			t.Fatal("redirected common Git directory accepted")
		}
		if _, err := os.Lstat(sentinel); !os.IsNotExist(err) {
			t.Fatalf("live verifier executed redirected fsmonitor: %v", err)
		}
	})
}
