package tasks

import (
	"bytes"
	"container/heap"
	"errors"
	"fmt"
	"strconv"

	"github.com/AndrewDryga/coop/internal/forkspace"
)

// rawCommitsOutside is every commit in head's history that is not in below's, from raw objects; below
// need not be an ancestor of head. It reads both histories side by side and stops where they have
// provably met, so a fork's few commits cost the same in a project of any size.
//
// Commit dates only choose what is read next. What ends the walk is ancestry read from the verified
// objects themselves, which a box can neither forge nor hide: see outsideWalk.settled.
func rawCommitsOutside(repo, below, head string) ([]rawReachableAuditCommit, error) {
	// A shallow clone lacks commits, and what rests on this answer refuses one: read it whole.
	if ShallowCheckout(repo) {
		for _, rev := range []string{below, head} {
			if _, err := rawReachableAuditCommits(repo, rev); err != nil {
				return nil, err
			}
		}
	}
	// Together the two histories may hold what each could alone.
	return rawCommitsOutsideLimit(repo, below, head, 2*auditReachableHistoryLimit, 2*auditReachableEdgeLimit, 2*auditReachableByteLimit)
}

func rawCommitsOutsideLimit(repo, below, head string, commitLimit, edgeLimit int, byteLimit int64) (outside []rawReachableAuditCommit, err error) {
	resolve := func(rev string) (string, error) {
		sha := forkspace.GitOut(repo, "rev-parse", "--verify", rev+"^{commit}")
		if !validAuditReopenHead(sha) {
			return "", fmt.Errorf("resolve raw audit terminal %s", rev)
		}
		return sha, nil
	}
	if below, err = resolve(below); err != nil {
		return nil, err
	}
	if head, err = resolve(head); err != nil {
		return nil, err
	}
	batch, err := openAuditCommitBatch(repo)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, batch.close()) }()
	return batch.commitsOutside(below, head, commitLimit, edgeLimit, byteLimit)
}

func (b *auditCommitBatch) commitsOutside(below, head string, commitLimit, edgeLimit int, byteLimit int64) ([]rawReachableAuditCommit, error) {
	walk := outsideWalk{nodes: map[string]*outsideCommit{}}
	if err := walk.reach(b, below, true); err != nil {
		return nil, err
	}
	if err := walk.reach(b, head, false); err != nil {
		return nil, err
	}
	expanded, edges, nextCheck := 0, 0, 0
	for len(walk.pending) > 0 {
		if walk.outsidePending == 0 && expanded >= nextCheck {
			if walk.settled() {
				break
			}
			nextCheck = expanded + expanded/4 + 1 // each check costs the commits read so far
		}
		node := heap.Pop(&walk.pending).(*outsideCommit)
		if !node.below {
			walk.outsidePending--
		}
		node.expanded = true
		walk.order = append(walk.order, node)
		expanded++
		edges += len(node.commit.parentIDs)
		switch {
		case expanded > commitLimit:
			return nil, fmt.Errorf("raw reachable audit history exceeds %d commits", commitLimit)
		case edges > edgeLimit:
			return nil, fmt.Errorf("raw reachable audit history exceeds %d parent edges", edgeLimit)
		case walk.bytes > byteLimit:
			return nil, fmt.Errorf("raw reachable audit history exceeds %d bytes", byteLimit)
		}
		for _, parent := range node.commit.parentIDs {
			if err := walk.reach(b, parent, node.below); err != nil {
				return nil, err
			}
		}
	}
	return walk.outside(head), nil
}

// outsideCommit is a commit rawCommitsOutside has read. below says it is known to be in below's
// history; expanded says its parents were read too.
type outsideCommit struct {
	commit          rawReachableAuditCommit
	date            int64
	below, expanded bool

	// For settled: the lowest outside commits it is an ancestor of, and its children not visited yet.
	roots    rootSet
	children int
}

type rootSet [settledRoots / 64]uint64

type outsideWalk struct {
	nodes          map[string]*outsideCommit
	order          []*outsideCommit // the expanded ones
	pending        newestFirst      // the ones that are not
	outsidePending int              // how many of pending are not known to be in below's history
	bytes          int64
}

// reach notes that sha is in the history walked, and in below's when below is set, which its known
// ancestors then are too.
func (w *outsideWalk) reach(batch *auditCommitBatch, sha string, below bool) error {
	if node := w.nodes[sha]; node != nil {
		if below {
			w.markBelow(node)
		}
		return nil
	}
	raw, err := batch.commit(sha)
	if err != nil {
		return err
	}
	w.bytes += int64(len(raw))
	_, parents, err := auditCommitHeaderFromRaw(sha, raw)
	if err != nil {
		return err
	}
	values, invalid := auditTaskTrailersFromRaw(raw)
	node := &outsideCommit{below: below, date: rawCommitDate(raw), commit: rawReachableAuditCommit{
		sha: sha, taskValues: values, taskBindingInvalid: invalid, parents: len(parents),
		firstParent: firstOf(parents), parentIDs: parents,
	}}
	w.nodes[sha] = node
	heap.Push(&w.pending, node)
	if !below {
		w.outsidePending++
	}
	return nil
}

func (w *outsideWalk) markBelow(node *outsideCommit) {
	stack := []*outsideCommit{node}
	for len(stack) > 0 {
		node, stack = stack[len(stack)-1], stack[:len(stack)-1]
		if node.below {
			continue
		}
		node.below = true
		if !node.expanded {
			w.outsidePending--
			continue
		}
		for _, parent := range node.commit.parentIDs {
			stack = append(stack, w.nodes[parent])
		}
	}
}

// settledRoots bounds how many lowest outside commits settled compares; past it the walk reads on.
const settledRoots = 256

// settled reports that no commit read so far as outside below's history can still turn out to be in
// it. Every pending commit is in that history, so only a path through one of them could show that.
// When each pending commit is an ancestor of every lowest outside commit, one whose parents are all
// in below's history, it is an ancestor of every outside commit, and such a path would be a cycle.
func (w *outsideWalk) settled() bool {
	var lowest []*outsideCommit
	for _, node := range w.order {
		if node.below {
			continue
		}
		low := true
		for _, parent := range node.commit.parentIDs {
			low = low && w.nodes[parent].below
		}
		if low {
			lowest = append(lowest, node)
		}
		if len(lowest) > settledRoots {
			return false
		}
	}
	// One pass over the history, children before parents, carries every root at once. A search from
	// each root would let a box that planted many make each check cost their number times as much.
	for _, nodes := range [][]*outsideCommit{w.order, w.pending} {
		for _, node := range nodes {
			node.roots, node.children = rootSet{}, 0
		}
	}
	for _, node := range w.order {
		for _, parent := range node.commit.parentIDs {
			w.nodes[parent].children++
		}
	}
	var all rootSet
	for i, node := range lowest {
		all[i/64] |= 1 << (i % 64)
		node.roots[i/64] |= 1 << (i % 64)
	}
	var ready []*outsideCommit
	for _, nodes := range [][]*outsideCommit{w.order, w.pending} {
		for _, node := range nodes {
			if node.children == 0 {
				ready = append(ready, node)
			}
		}
	}
	for len(ready) > 0 {
		node := ready[len(ready)-1]
		ready = ready[:len(ready)-1]
		if !node.expanded {
			if node.roots != all {
				return false
			}
			continue
		}
		for _, id := range node.commit.parentIDs {
			parent := w.nodes[id]
			for i, bits := range node.roots {
				parent.roots[i] |= bits
			}
			if parent.children--; parent.children == 0 {
				ready = append(ready, parent)
			}
		}
	}
	return true
}

// outside lists the commits outside below's history, first parents before the others.
func (w *outsideWalk) outside(head string) []rawReachableAuditCommit {
	found := []rawReachableAuditCommit{}
	seen := map[string]bool{}
	stack := []string{head}
	for len(stack) > 0 {
		node := w.nodes[stack[len(stack)-1]]
		stack = stack[:len(stack)-1]
		if node.below || seen[node.commit.sha] {
			continue
		}
		seen[node.commit.sha] = true
		found = append(found, node.commit)
		for i := len(node.commit.parentIDs) - 1; i >= 0; i-- {
			stack = append(stack, node.commit.parentIDs[i])
		}
	}
	return found
}

// rawCommitDate is a commit's committer time, 0 when it has none that reads.
func rawCommitDate(raw []byte) int64 {
	header, _, _ := bytes.Cut(raw, []byte("\n\n"))
	_, line, _ := bytes.Cut(header, []byte("\ncommitter "))
	line, _, _ = bytes.Cut(line, []byte("\n"))
	fields := bytes.Fields(line)
	if len(fields) < 2 {
		return 0
	}
	date, _ := strconv.ParseInt(string(fields[len(fields)-2]), 10, 64)
	return date
}

// newestFirst is a heap of commits by date.
type newestFirst []*outsideCommit

func (h newestFirst) Len() int           { return len(h) }
func (h newestFirst) Less(i, j int) bool { return h[i].date > h[j].date }
func (h newestFirst) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *newestFirst) Push(x any)        { *h = append(*h, x.(*outsideCommit)) }
func (h *newestFirst) Pop() any {
	old := *h
	last := old[len(old)-1]
	*h = old[:len(old)-1]
	return last
}
