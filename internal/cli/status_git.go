package cli

import (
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

// statusClosingCommits gives each done task the commits that carry its Coop-Task trailer, newest
// first, among the newest closingCommitScan such commits, for the closingTasks done tasks whose
// commits are newest. A task is marked done after its commit, so the log is kept by HEAD and the
// done tasks are picked from it at every read.
func statusClosingCommits(repo string, list []tasks.ProjectTaskSnapshot) {
	head := forkspace.GitOut(repo, "rev-parse", "--verify", "-q", "HEAD")
	if head == "" {
		return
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
	done := map[string]int{}
	for i := range list {
		if list[i].State == "done" {
			done[list[i].ID] = i
		}
	}
	var picked []string
	for _, id := range cached.order {
		if _, ok := done[id]; ok && len(picked) < closingTasks {
			picked = append(picked, id)
		}
	}
	// The line counts of the commits not counted before, in one git call.
	statusGitCache.Lock()
	var missing []string
	for _, id := range picked {
		for _, c := range cached.byTask[id] {
			if _, ok := statusGitCache.stats[c.SHA]; !ok {
				missing = append(missing, c.SHA)
			}
		}
	}
	statusGitCache.Unlock()
	if len(missing) > 0 {
		stats := parseNumstatLog(forkspace.GitOut(repo, append([]string{"log", "--no-walk=unsorted", "--numstat", "--format=%x1e%H"}, missing...)...))
		statusGitCache.Lock()
		for _, sha := range missing {
			statusGitCache.stats[sha] = stats[sha] // a commit git did not list counts as no lines
		}
		statusGitCache.Unlock()
	}
	statusGitCache.Lock()
	defer statusGitCache.Unlock()
	for _, id := range picked {
		commits := slices.Clone(cached.byTask[id])
		for i := range commits {
			counts := statusGitCache.stats[commits[i].SHA]
			commits[i].Added, commits[i].Removed = counts[0], counts[1]
		}
		list[done[id]].ClosingCommits = commits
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
