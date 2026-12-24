package forkctl

import (
	"slices"
	"strings"
	"sync"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/tasks"
)

// forkDiffRange is what `git diff` compares to read the change a fork's review ref adds to the
// checked-out branch: from where the two part, or, when the fork still holds copies of commits the
// branch has since rewritten, from the newest of those copies. forkLogRange is the same for the
// commits. See forkOwnBase for when the copies are set aside.
func forkDiffRange(repo, ref string) string {
	if base := forkOwnBase(repo, ref); base != "" {
		return base + ".." + ref
	}
	return "HEAD..." + ref
}

func forkLogRange(repo, ref string) string {
	if base := forkOwnBase(repo, ref); base != "" {
		return base + ".." + ref
	}
	return "HEAD.." + ref
}

var ownBases sync.Map // repo, branch commit and fork commit → the own base, "" for none

// forkOwnBase is the newest leading commit of a fork's review ref that is a copy of a commit the
// branch has rewritten (tasks.ForkOwnBase), "" when there is none or it cannot be told.
//
// Only a fork that was given tasks has one. Its merge lands a reviewed candidate: that rebase
// replays only the commits above this same base, and the land refuses unless what it made is the
// change read from it, so a commit set aside here does not land. The base is read against the
// branch as it is now: a branch that later loses a rewritten commit gives the fork's copy of it
// back to the fork, and the merge's own policy scan reads it then. A fork without tasks merges
// with no such check: its changes are always read from where it parts from the branch, which shows
// more, never less. Every failure falls back to that too.
func forkOwnBase(repo, ref string) string {
	name, ok := strings.CutPrefix(strings.TrimPrefix(ref, "refs/heads/"), "review/")
	if !ok {
		return ""
	}
	// Read from co:op's own records first: most refs are no such fork, and cost no git run.
	identity, ok, err := forkspace.ReadGeneration(repo, name)
	if err != nil || !ok {
		return ""
	}
	// An isolated fork's merge replays everything above the boundary it published.
	if isolated, err := forkspace.IsolatedGeneration(repo, identity); err != nil || isolated {
		return ""
	}
	indexes, problems := tasks.IndexedForkAssignments(repo, identity)
	if len(problems) > 0 || len(indexes) == 0 {
		return ""
	}
	parent := forkspace.GitOut(repo, "rev-parse", "--verify", "HEAD^{commit}")
	head := forkspace.GitOut(repo, "rev-parse", "--verify", "refs/heads/review/"+name+"^{commit}")
	if !forkspace.ValidObjectID(parent) || !forkspace.ValidObjectID(head) {
		return ""
	}
	// Every task the fork was given, and every task its reviewed candidate lands: the merge reads
	// the candidate's, and this must set aside no commit that one keeps.
	var own []string
	for _, index := range indexes {
		own = append(own, index.Task.Ref.ID)
	}
	candidate, has, err := tasks.ReadForkCandidate(repo, identity)
	if err != nil {
		return ""
	}
	if has {
		own = append(own, candidate.TaskIDs()...)
	}
	slices.Sort(own)
	key := strings.Join(append([]string{repo, string(identity.Generation), parent, head}, own...), "\x00")
	if base, ok := ownBases.Load(key); ok {
		return base.(string)
	}
	base, copies, err := tasks.ForkOwnBase(repo, parent, head, own)
	if err != nil || copies == 0 {
		base = ""
	}
	ownBases.Store(key, base)
	return base
}
