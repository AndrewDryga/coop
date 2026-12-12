package cli

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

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
// runs the slow git log once per commit, not once per read. A commit's line counts never change,
// so they are kept by commit across HEADs.
var statusGitCache = struct {
	sync.Mutex
	closing  map[string]closingAt // by repo
	unpushed map[string]unpushedAt
	stats    map[string][2]int // by commit: lines added, removed
}{closing: map[string]closingAt{}, unpushed: map[string]unpushedAt{}, stats: map[string][2]int{}}

// closingAt is the trailer commits git log listed at one HEAD: each task id's commits, newest
// first, without line counts, and the task ids in the order their newest commit came.
type closingAt struct {
	head   string
	byTask map[string][]tasks.ClosingCommit
	order  []string
}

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
	statusGitCache.Unlock()
	if !ok || cached.head != head {
		cached = readClosingLog(repo, head)
		statusGitCache.Lock()
		statusGitCache.closing[repo] = cached
		statusGitCache.Unlock()
	}
	countClosingLines(repo, cached, cached.order[:min(closingTasks, len(cached.order))])
	return cached
}

// statusClosingCommits gives each done task the commits that carry its Coop-Task trailer, newest
// first, among the newest closingCommitScan such commits (log, statusClosingLog's), for the
// closingTasks done tasks whose commits are newest. A task is marked done after its commit, so the
// log is kept by HEAD and the done tasks are picked from it at every read.
func statusClosingCommits(repo string, log closingAt, list []tasks.ProjectTaskSnapshot) {
	done := map[string]int{}
	for i := range list {
		if list[i].State == "done" {
			done[list[i].ID] = i
		}
	}
	var picked []string
	for _, id := range log.order {
		if _, ok := done[id]; ok && len(picked) < closingTasks {
			picked = append(picked, id)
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
		list[done[id]].ClosingCommits = commits
	}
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
	for _, sha := range missing {
		statusGitCache.stats[sha] = stats[sha] // a commit git did not list counts as no lines
	}
}

// readClosingLog lists the newest closingCommitScan commits with a Coop-Task trailer reachable
// from head, by the task ids their trailers name.
func readClosingLog(repo, head string) closingAt {
	out := forkspace.GitOut(repo, "log", "-n", strconv.Itoa(closingCommitScan), "--grep=^Coop-Task: ",
		"--format=%H%x1f%s%x1f%(trailers:key=Coop-Task,valueonly,separator=%x1d)%x1e", head)
	log := closingAt{head: head, byTask: map[string][]tasks.ClosingCommit{}}
	for _, record := range strings.Split(out, "\x1e") {
		fields := strings.Split(strings.TrimSpace(record), "\x1f")
		if len(fields) != 3 {
			continue
		}
		for _, id := range strings.Split(fields[2], "\x1d") {
			if id = strings.TrimSpace(id); id == "" {
				continue
			}
			if _, seen := log.byTask[id]; !seen {
				log.order = append(log.order, id)
			}
			log.byTask[id] = append(log.byTask[id], tasks.ClosingCommit{SHA: fields[0], Subject: fields[1]})
		}
	}
	return log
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
	for _, record := range strings.Split(out, "\x1e") {
		lines := strings.Split(strings.TrimSpace(record), "\n")
		sha := strings.TrimSpace(lines[0])
		if sha == "" {
			continue
		}
		var counts [2]int
		for _, line := range lines[1:] {
			fields := strings.SplitN(line, "\t", 3)
			if len(fields) != 3 {
				continue
			}
			added, _ := strconv.Atoi(fields[0])
			removed, _ := strconv.Atoi(fields[1])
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
