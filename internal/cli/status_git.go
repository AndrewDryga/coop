package cli

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/tasks"
)

// statusWorktree is a project checked out as a linked Git worktree: the repository it belongs to,
// whether it has uncommitted changes, and the commits its upstream (or, with none, the remote's
// default branch) does not have.
type statusWorktree struct {
	WorktreeOf string          `json:"worktree_of"`
	Dirty      bool            `json:"dirty"`
	Unpushed   []statusShaLine `json:"unpushed"`
}

type statusShaLine struct {
	SHA     string `json:"sha"`
	Subject string `json:"subject"`
}

const (
	// closingCommitScan is how many of the newest commits with a Coop-Task trailer are read, and
	// closingTasks how many done tasks, newest first, get their commits' line counts.
	closingCommitScan = 300
	closingTasks      = 50
	// unpushedLimit bounds a worktree's unpushed list, as branch.ahead is bounded.
	unpushedLimit = 200
)

// statusGitCache keeps what a HEAD decides, so a --watch that reads the project every few seconds
// runs the slow git log once, then reads only the commits a new HEAD adds. A commit's line counts
// never change, so they are kept by commit across HEADs.
var statusGitCache = struct {
	sync.Mutex
	closing  map[string]closingAt // by repo
	unpushed map[string]unpushedAt
	stats    map[string][2]int // by commit: lines added, removed
	saved    map[string]bool   // by repo: its closing log has a file (saveClosingLog)
}{closing: map[string]closingAt{}, saved: map[string]bool{}, unpushed: map[string]unpushedAt{}, stats: map[string][2]int{}}

// closingAt is the trailer commits git log listed at one HEAD: each task id's commits, newest
// first, without line counts, and the task ids in the order their newest commit came.
type closingAt struct {
	head   string
	byTask map[string][]tasks.ClosingCommit
	order  []string
	// written is when each commit was written, by commit: the time a rebase keeps. It tells apart
	// two done tasks of one id in two queues of a project (closingOwner).
	written map[string]time.Time
	records []closingRecord // what the rest is built from, newest first
}

// closingRecord is one trailer commit as git log listed it. committed orders the commits a new HEAD
// adds among those already read: a merge can bring in commits older than some of them.
type closingRecord struct {
	Commit    tasks.ClosingCommit `json:"commit"`
	IDs       []string            `json:"ids"`
	Written   time.Time           `json:"written"`
	Committed time.Time           `json:"committed"`
}

// savedClosingLog is a closing log kept on disk between processes. A repository with few closing
// commits is searched to its first one, over a second at 300,000 commits, so the next process
// starts from the last search and reads only the commits since.
type savedClosingLog struct {
	Version int             `json:"version"`
	Repo    string          `json:"repo"`
	Head    string          `json:"head"`
	Records []closingRecord `json:"records"`
}

const (
	savedClosingVersion = 1
	maxSavedClosing     = 4 << 20
)

// closingLogSlow is how long a search takes before its result is worth a file.
var closingLogSlow = 200 * time.Millisecond

type unpushedAt struct {
	head, base string
	commits    []statusShaLine
}

// statusClosingLog is the trailer commits at HEAD, read once per HEAD, with the lines counted of the
// commits of the closingTasks task ids whose commits are newest. Those are the done tasks, but for
// one whose work is committed and not yet marked done, so statusClosingCommits, which waits for the
// task read to know which tasks are done, rarely has a commit left to count. A repository without a
// HEAD has an empty log.
func statusClosingLog(repo string) closingAt {
	head := forkspace.GitOut(repo, "rev-parse", "--verify", "-q", "HEAD")
	if head == "" {
		return closingAt{}
	}
	statusGitCache.Lock()
	cached, ok := statusGitCache.closing[repo]
	saved := statusGitCache.saved[repo]
	statusGitCache.Unlock()
	if !ok {
		cached = loadClosingLog(repo)
		saved = cached.head != ""
	}
	if cached.head != head {
		started := time.Now()
		var err error
		if cached, err = readClosingLog(repo, head, cached); err != nil {
			return closingAt{} // not kept, so the next read asks git again
		}
		// A log with a file is written again at each new HEAD: it stays short to continue from, and a
		// project in use keeps its file.
		if saved || time.Since(started) >= closingLogSlow {
			saved = saveClosingLog(repo, cached)
		}
	}
	statusGitCache.Lock()
	statusGitCache.closing[repo], statusGitCache.saved[repo] = cached, saved
	statusGitCache.Unlock()
	countClosingLines(repo, cached, cached.order[:min(closingTasks, len(cached.order))])
	return cached
}

// statusClosingCommits gives each done task the commits that carry its Coop-Task trailer, newest
// first, among the newest closingCommitScan such commits (log, statusClosingLog's), for the
// closingTasks done tasks whose commits are newest. A task is marked done after its commit, so the
// log is kept by HEAD and the done tasks are picked from it at every read.
func statusClosingCommits(repo string, log closingAt, list []tasks.ProjectTaskSnapshot) {
	done := map[string][]int{} // one id can be done in two queues of a project
	for i := range list {
		if list[i].State == "done" && len(log.byTask[list[i].ID]) != 0 {
			done[list[i].ID] = append(done[list[i].ID], i)
		}
	}
	var picked []string
	for _, id := range log.order {
		if _, ok := done[id]; ok {
			picked = append(picked, id)
			if len(picked) == closingTasks {
				break
			}
		}
	}
	countClosingLines(repo, log, picked)
	statusGitCache.Lock()
	defer statusGitCache.Unlock()
	for _, id := range picked {
		commits := slices.Clone(log.byTask[id])
		for i := range commits {
			counts := statusGitCache.stats[commits[i].SHA]
			commits[i].Added, commits[i].Removed = counts[0], counts[1]
		}
		owners := done[id]
		if len(owners) == 1 {
			list[owners[0]].ClosingCommits = commits
			continue
		}
		closed := make([]time.Time, len(owners))
		for i, at := range owners {
			closed[i] = taskClosedAt(list[at])
		}
		for _, commit := range commits {
			at := owners[closingOwner(log.written[commit.SHA], closed)]
			list[at].ClosingCommits = append(list[at].ClosingCommits, commit)
		}
	}
}

// taskClosedAt is when a done task entered done: its log's note, else its last change.
func taskClosedAt(task tasks.ProjectTaskSnapshot) time.Time {
	for i := len(task.StatePeriods) - 1; i >= 0; i-- {
		if task.StatePeriods[i].State == "done" {
			return task.StatePeriods[i].Since
		}
	}
	return task.UpdatedAt
}

// closingOwner picks which of several done tasks of one id a commit written at `written` closed.
// The trailer holds only the id. A task is marked done after its commit, so the commit belongs to
// the task that was done first at or after it, and a commit written after all of them to the one
// done last. The desktop app applies the same rule (World::closes in gui/src/model.rs).
func closingOwner(written time.Time, closed []time.Time) int {
	owner, last := -1, 0
	for i, at := range closed {
		if at.After(closed[last]) {
			last = i
		}
		if !at.Before(written) && (owner < 0 || at.Before(closed[owner])) {
			owner = i
		}
	}
	if owner < 0 {
		return last
	}
	return owner
}

// countClosingLines counts the lines of the commits of ids, in log, that were not counted before.
func countClosingLines(repo string, log closingAt, ids []string) {
	statusGitCache.Lock()
	var missing []string
	for _, id := range ids {
		for _, c := range log.byTask[id] {
			if _, ok := statusGitCache.stats[c.SHA]; !ok {
				missing = append(missing, c.SHA)
			}
		}
	}
	statusGitCache.Unlock()
	if len(missing) == 0 {
		return
	}
	stats := readNumstats(repo, missing)
	statusGitCache.Lock()
	defer statusGitCache.Unlock()
	maps.Copy(statusGitCache.stats, stats) // a commit git did not list, after a failure, is asked for again
}

// readClosingLog lists the newest closingCommitScan commits with a Coop-Task trailer reachable from
// head, by the task ids their trailers name. The limit counts matches, so git walks the whole history
// where few commits match. When head descends from the HEAD of known, the log read before it, only
// the commits since are read.
func readClosingLog(repo, head string, known closingAt) (closingAt, error) {
	args := []string{"log", "-n", strconv.Itoa(closingCommitScan), "--grep=^Coop-Task: ",
		"--format=%H%x1f%s%x1f%(trailers:key=Coop-Task,valueonly,separator=%x1d)%x1f%at%x1f%ct%x1e", head}
	if known.head != "" && forkspace.GitOut(repo, "merge-base", known.head, head) == known.head {
		args = append(args, "^"+known.head)
	} else {
		known = closingAt{}
	}
	out, err := forkspace.GitOutErr(repo, args...)
	if err != nil {
		return closingAt{}, err
	}
	records := parseClosingLog(out)
	if len(known.records) != 0 {
		records = append(records, known.records...)
		slices.SortStableFunc(records, func(a, b closingRecord) int { return b.Committed.Compare(a.Committed) })
		records = records[:min(closingCommitScan, len(records))]
	}
	return newClosingLog(head, records), nil
}

// newClosingLog groups records, newest first, by the task ids their trailers name.
func newClosingLog(head string, records []closingRecord) closingAt {
	log := closingAt{head: head, byTask: map[string][]tasks.ClosingCommit{}, written: map[string]time.Time{}, records: records}
	for _, record := range records {
		if !record.Written.IsZero() {
			log.written[record.Commit.SHA] = record.Written
		}
		for _, id := range record.IDs {
			if _, seen := log.byTask[id]; !seen {
				log.order = append(log.order, id)
			}
			log.byTask[id] = append(log.byTask[id], record.Commit)
		}
	}
	return log
}

func closingLogDir() (string, error) {
	state, err := config.StateHome()
	if err != nil {
		return "", err
	}
	return filepath.Join(state, "coop", "status-history"), nil
}

// loadClosingLog is the log saveClosingLog kept for repo, or an empty one. readClosingLog checks
// that its head is still an ancestor before it uses the rest.
func loadClosingLog(repo string) closingAt {
	dir, err := closingLogDir()
	if err != nil {
		return closingAt{}
	}
	file := box.KnownProjectFile(dir, repo)
	if info, err := os.Lstat(file); err != nil || !info.Mode().IsRegular() || info.Size() > maxSavedClosing {
		return closingAt{}
	}
	data, err := os.ReadFile(file)
	var saved savedClosingLog
	if err != nil || json.Unmarshal(data, &saved) != nil || saved.Version != savedClosingVersion || saved.Repo != repo ||
		len(saved.Head) < 40 || !lowerHex(saved.Head) || len(saved.Records) > closingCommitScan {
		return closingAt{}
	}
	for _, record := range saved.Records { // these become git arguments
		if len(record.Commit.SHA) != len(saved.Head) || !lowerHex(record.Commit.SHA) {
			return closingAt{}
		}
	}
	return newClosingLog(saved.Head, saved.Records)
}

func lowerHex(s string) bool { return strings.Trim(s, "0123456789abcdef") == "" }

// saveClosingLog keeps log for the next process and reports whether it did. Best effort: without it
// the history is searched again. A shallow clone's log is not kept, since git fetch can add older commits below its head.
func saveClosingLog(repo string, log closingAt) bool {
	dir, err := closingLogDir()
	if err != nil || forkspace.GitOut(repo, "rev-parse", "--is-shallow-repository") != "false" {
		return false
	}
	data, err := json.Marshal(savedClosingLog{Version: savedClosingVersion, Repo: repo, Head: log.head, Records: log.records})
	if err != nil || len(data) > maxSavedClosing || os.MkdirAll(dir, 0o700) != nil ||
		config.WriteFileAtomic(box.KnownProjectFile(dir, repo), data) != nil {
		return false
	}
	// A project that is gone leaves its file. One still in use is searched and written again.
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		if info, err := entry.Info(); err == nil && time.Since(info.ModTime()) > box.KnownProjectKept {
			_ = os.Remove(filepath.Join(dir, entry.Name()))
		}
	}
	return true
}

// parseClosingLog reads readClosingLog's format: commit, subject, task ids, author and commit time.
func parseClosingLog(out string) []closingRecord {
	var records []closingRecord
	for raw := range strings.SplitSeq(out, "\x1e") {
		fields := strings.Split(strings.TrimSpace(raw), "\x1f")
		if len(fields) != 5 {
			continue
		}
		record := closingRecord{Commit: tasks.ClosingCommit{SHA: fields[0], Subject: fields[1]}}
		if seconds, err := strconv.ParseInt(fields[3], 10, 64); err == nil {
			record.Written = time.Unix(seconds, 0)
		}
		if seconds, err := strconv.ParseInt(fields[4], 10, 64); err == nil {
			record.Committed = time.Unix(seconds, 0)
		}
		for id := range strings.SplitSeq(fields[2], "\x1d") {
			if id = strings.TrimSpace(id); id != "" {
				record.IDs = append(record.IDs, id)
			}
		}
		records = append(records, record)
	}
	return records
}

// numstatCalls is how many git calls count the lines of closing commits at once. Git diffs each
// commit for its counts, a few milliseconds apiece, so fifty tasks' commits in one call took a third
// of a second.
const numstatCalls = 8

// readNumstats counts the lines each commit in shas added and removed, split over numstatCalls git
// calls run side by side.
func readNumstats(repo string, shas []string) map[string][2]int {
	stats := map[string][2]int{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for chunk := range slices.Chunk(shas, max(1, (len(shas)+numstatCalls-1)/numstatCalls)) {
		wg.Go(func() {
			counted := parseNumstatLog(forkspace.GitOut(repo, append([]string{"log", "--no-walk=unsorted", "--numstat", "--format=%x1e%H"}, chunk...)...))
			mu.Lock()
			maps.Copy(stats, counted)
			mu.Unlock()
		})
	}
	wg.Wait()
	return stats
}

// parseNumstatLog reads git log --numstat --format=%x1e%H: each commit's lines added and removed,
// a binary file counting none.
func parseNumstatLog(out string) map[string][2]int {
	stats := map[string][2]int{}
	for record := range strings.SplitSeq(out, "\x1e") {
		sha, lines, _ := strings.Cut(strings.TrimSpace(record), "\n")
		sha = strings.TrimSpace(sha)
		if sha == "" {
			continue
		}
		var counts [2]int
		for line := range strings.SplitSeq(lines, "\n") {
			add, rest, _ := strings.Cut(line, "\t")
			remove, _, ok := strings.Cut(rest, "\t")
			if !ok {
				continue
			}
			added, _ := strconv.Atoi(add)
			removed, _ := strconv.Atoi(remove)
			counts[0] += added
			counts[1] += removed
		}
		stats[sha] = counts
	}
	return stats
}

// linkedWorktreeCommonDir is the shared Git folder of a linked worktree, read from the worktree's
// .git file and the commondir file it points to, or "" when repo is no linked worktree. git
// rev-parse cannot say: coop runs git through a view of its own Git folder.
func linkedWorktreeCommonDir(repo string) string {
	dotGit := filepath.Join(repo, ".git")
	if info, err := os.Lstat(dotGit); err != nil || !info.Mode().IsRegular() {
		return ""
	}
	data, err := os.ReadFile(dotGit)
	if err != nil {
		return ""
	}
	gitDir, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "gitdir:")
	if !ok {
		return ""
	}
	if gitDir = strings.TrimSpace(gitDir); !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(repo, gitDir)
	}
	data, err = os.ReadFile(filepath.Join(gitDir, "commondir"))
	if err != nil {
		return ""
	}
	common := strings.TrimSpace(string(data))
	if !filepath.IsAbs(common) {
		common = filepath.Join(gitDir, common)
	}
	return filepath.Clean(common)
}

// statusWorktreeOf is the project's worktree facts when it is a linked worktree, else nil. The
// unpushed commits are kept for the same HEAD and base; dirty is read every time.
func statusWorktreeOf(repo string) *statusWorktree {
	common := linkedWorktreeCommonDir(repo)
	if common == "" {
		return nil
	}
	worktree := &statusWorktree{WorktreeOf: common, Unpushed: []statusShaLine{}}
	if filepath.Base(common) == ".git" {
		worktree.WorktreeOf = filepath.Dir(common)
	}
	worktree.Dirty = forkspace.GitOut(repo, "status", "--porcelain", "--untracked-files=normal", "--ignore-submodules=all") != ""
	head := forkspace.GitOut(repo, "rev-parse", "--verify", "-q", "HEAD")
	base := forkspace.GitOut(repo, "rev-parse", "--verify", "-q", "@{upstream}")
	if base == "" {
		base = forkspace.GitOut(repo, "rev-parse", "--verify", "-q", "refs/remotes/origin/HEAD")
	}
	if head == "" || base == "" {
		return worktree
	}
	statusGitCache.Lock()
	cached, ok := statusGitCache.unpushed[repo]
	statusGitCache.Unlock()
	if !ok || cached.head != head || cached.base != base {
		cached = unpushedAt{head: head, base: base, commits: []statusShaLine{}}
		out := forkspace.GitOut(repo, "log", "-n", strconv.Itoa(unpushedLimit), "--format=%H%x1f%s", base+".."+head)
		for _, line := range strings.Split(out, "\n") {
			if sha, subject, ok := strings.Cut(line, "\x1f"); ok {
				cached.commits = append(cached.commits, statusShaLine{SHA: sha, Subject: subject})
			}
		}
		statusGitCache.Lock()
		statusGitCache.unpushed[repo] = cached
		statusGitCache.Unlock()
	}
	worktree.Unpushed = cached.commits
	return worktree
}
