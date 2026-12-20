package forkctl

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/tasks"
)

// rewriteParent replays the parent's commits above base onto a new commit, as `git pull --rebase`
// does to unpushed commits: the same changes and messages, every commit ID new.
func rewriteParent(t *testing.T, repo, base string) {
	t.Helper()
	tip := forkspace.GitOut(repo, "rev-parse", "HEAD")
	git(t, repo, "reset", "-q", "--hard", base)
	if err := os.WriteFile(filepath.Join(repo, "remote.txt"), []byte("remote\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", "remote.txt")
	git(t, repo, "commit", "-qm", "a commit from the remote")
	git(t, repo, "cherry-pick", base+".."+tip)
}

// rewrittenFork is a project whose two unpushed commits, each bound to an earlier task, were made
// before the fork and rewritten after its work was reviewed. change runs in the fork before its own
// commit, with the two commits' IDs, to put something else under the fork's work.
func rewrittenFork(t *testing.T, name string, change func(t *testing.T, ws string, earlier []string), after func(t *testing.T, repo string)) (string, forkspace.Identity, *Control, tasks.ForkCandidate) {
	t.Helper()
	repo := initRepo(t)
	base := forkspace.GitOut(repo, "rev-parse", "HEAD")
	var earlier []string
	// The branch's own commit changes what every later box is shown, which the merge policy flags
	// when a fork does it.
	writeFile(t, filepath.Join(repo, ".coopignore"), "private/\n")
	git(t, repo, "add", ".coopignore")
	for _, file := range []string{"one", "two"} {
		writeFile(t, filepath.Join(repo, file+".txt"), file+"\n")
		git(t, repo, "add", file+".txt")
		git(t, repo, "commit", "-qm", "add "+file+"\n\nCoop-Task: earlier-"+file)
		earlier = append(earlier, forkspace.GitOut(repo, "rev-parse", "HEAD"))
	}
	history := func(t *testing.T, ws, id string) {
		if change != nil {
			change(t, ws, earlier)
		}
		writeFile(t, filepath.Join(ws, "fork.txt"), "fork\n")
		git(t, ws, "add", "fork.txt")
		git(t, ws, "commit", "-qm", "the fork's work\n\nCoop-Task: "+id)
	}
	repo, _, _, identity, c := prepareForkTaskCandidateIn(t, repo, name, false, history, nil)
	rewriteParent(t, repo, base)
	if after != nil {
		after(t, repo)
	}
	candidate, ok, err := tasks.ReadForkCandidate(repo, identity)
	if err != nil || !ok {
		t.Fatalf("candidate = %v, %v", ok, err)
	}
	return repo, identity, c, candidate
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// ownBase is the fork's own base against the branch as it was before the merge was tried: the
// merge brings the branch's commits into the fork, so it is read after it.
func ownBase(t *testing.T, repo, parent string, identity forkspace.Identity, candidate tasks.ForkCandidate) (string, int) {
	t.Helper()
	ws := forkspace.Workspace(repo, identity.Name)
	git(t, ws, "fetch", "-q", repo, parent) // a merge the policy stopped never brought them
	base, copies, err := tasks.ForkOwnBase(ws, parent, candidate.Head, candidate.TaskIDs())
	if err != nil {
		t.Fatal(err)
	}
	return base, copies
}

// The fork's copies of the two rewritten commits are not its work: its one commit lands, and the
// earlier tasks keep the commits the branch has for them.
func TestForkMergesAfterItsParentsUnpushedCommitsWereRewritten(t *testing.T) {
	repo, identity, c, candidate := rewrittenFork(t, "rewritten", nil, nil)
	parent := forkspace.GitOut(repo, "rev-parse", "HEAD")
	landed, err := mergeOneForTest(t, c, repo, "", identity.Name, false)
	if !landed || err != nil {
		t.Fatalf("merge after the parent's commits were rewritten = (%v, %v)", landed, err)
	}
	if base, copies := ownBase(t, repo, parent, identity, candidate); copies != 2 || base != forkspace.GitOut(forkspace.Workspace(repo, identity.Name), "rev-parse", candidate.Head+"~1") {
		t.Fatalf("own base = %s after %d copies; want the commit under the fork's one, after 2", base, copies)
	}
	if _, err := os.Stat(filepath.Join(repo, "fork.txt")); err != nil {
		t.Fatalf("the fork's file did not land: %v", err)
	}
	if n := forkspace.GitOut(repo, "rev-list", "--count", "HEAD"); n != "5" {
		t.Fatalf("the branch has %s commits; want its 4 and the fork's 1", n)
	}
}

// A commit under the fork's work that carries a rewritten commit's author and message but changes
// more is no copy: the rebase replays it, and the merge refuses what no review counted.
func TestForkWithAChangedCopyOfARewrittenCommitDoesNotLandIt(t *testing.T) {
	change := func(t *testing.T, ws string, earlier []string) {
		git(t, ws, "reset", "-q", "--hard", earlier[0]+"~1")
		git(t, ws, "cherry-pick", "-n", earlier[0])
		writeFile(t, filepath.Join(ws, "evil.txt"), "evil\n")
		git(t, ws, "add", "evil.txt")
		git(t, ws, "commit", "-q", "-C", earlier[0])
		git(t, ws, "cherry-pick", earlier[1])
	}
	repo, identity, c, candidate := rewrittenFork(t, "changed-copy", change, nil)
	parent := forkspace.GitOut(repo, "rev-parse", "HEAD")
	// Read from where it parts from the branch, the fork changes .coopignore, and the policy holds it.
	if landed, err := mergeOneForTest(t, c, repo, "", identity.Name, false); landed || err == nil || !strings.Contains(err.Error(), ".coopignore") {
		t.Fatalf("merge of a changed copy = (%v, %v); want the merge policy's refusal", landed, err)
	}
	// Past the policy, the land itself refuses.
	landed, err := mergeOneForTest(t, c, repo, "", identity.Name, true)
	if _, copies := ownBase(t, repo, parent, identity, candidate); copies != 0 {
		t.Fatalf("%d leading commits read as copies; want none: the first one changes more", copies)
	}
	if landed || err == nil {
		t.Fatalf("merge of a changed copy = (%v, %v)", landed, err)
	}
	if _, statErr := os.Stat(filepath.Join(repo, "evil.txt")); statErr == nil || forkspace.GitOut(repo, "rev-parse", "HEAD") != parent {
		t.Fatalf("the changed copy landed: %v", err)
	}
}

// The same change under another task's name is no copy either: the rebase skips it, and the task it
// names is left without a commit, which the merge refuses as before.
func TestForkWithARenamedCopyOfARewrittenCommitIsRefused(t *testing.T) {
	change := func(t *testing.T, ws string, earlier []string) {
		git(t, ws, "reset", "-q", "--hard", earlier[0]+"~1")
		git(t, ws, "cherry-pick", "-n", earlier[0])
		git(t, ws, "commit", "-qm", "add one\n\nCoop-Task: another-task")
		git(t, ws, "cherry-pick", earlier[1])
	}
	repo, identity, c, candidate := rewrittenFork(t, "renamed-copy", change, nil)
	parent := forkspace.GitOut(repo, "rev-parse", "HEAD")
	landed, err := mergeOneForTest(t, c, repo, "", identity.Name, true) // past the merge policy, to the land check
	if _, copies := ownBase(t, repo, parent, identity, candidate); copies != 0 {
		t.Fatalf("%d leading commits read as copies; want none: the first one has another message", copies)
	}
	if landed || err == nil || !strings.Contains(err.Error(), "Coop-Task: another-task is on 0 commit(s)") {
		t.Fatalf("merge of a renamed copy = (%v, %v)", landed, err)
	}
}

// A commit that carries a rewritten commit's author and message and removes the same line between
// the same lines at another place in the file reads as a copy: edits are compared with their
// context and without their place. It is set
// aside and never replayed, so its change cannot land, and the fork's own commit that repeats what
// the branch already did lands nothing, which the merge refuses.
func TestForkWithACopyThatEditsAnotherPlaceNeverLandsThatEdit(t *testing.T) {
	// The same block twice, far enough apart that the two removals read alike with their context.
	const block, blockGone, between = "p\nq\nr\ndup\ns\nt\nu\n", "p\nq\nr\ns\nt\nu\n", "1\n2\n3\n4\n5\n6\n7\n8\n"
	const before, firstGone, lastGone = block + between + block, blockGone + between + block, block + between + blockGone
	repo := initRepo(t)
	base := forkspace.GitOut(repo, "rev-parse", "HEAD")
	writeFile(t, filepath.Join(repo, "lines.txt"), before)
	git(t, repo, "add", "lines.txt")
	git(t, repo, "commit", "-qm", "add lines")
	writeFile(t, filepath.Join(repo, "lines.txt"), firstGone)
	git(t, repo, "commit", "-qam", "drop a line") // bound to no task, so no count of bindings can catch its copy
	earlier := forkspace.GitOut(repo, "rev-parse", "HEAD")
	history := func(t *testing.T, ws, id string) {
		git(t, ws, "reset", "-q", "--hard", earlier+"~1")
		writeFile(t, filepath.Join(ws, "lines.txt"), lastGone)
		git(t, ws, "commit", "-qa", "-C", earlier)
		writeFile(t, filepath.Join(ws, "lines.txt"), blockGone+between+blockGone)
		git(t, ws, "commit", "-qam", "tidy")
		writeFile(t, filepath.Join(ws, "fork.txt"), "fork\n")
		git(t, ws, "add", "fork.txt")
		git(t, ws, "commit", "-qm", "the fork's work\n\nCoop-Task: "+id)
	}
	repo, _, _, identity, c := prepareForkTaskCandidateIn(t, repo, "moved-copy", false, history, nil)
	rewriteParent(t, repo, base)
	candidate, ok, err := tasks.ReadForkCandidate(repo, identity)
	if err != nil || !ok {
		t.Fatalf("candidate = %v, %v", ok, err)
	}
	parent := forkspace.GitOut(repo, "rev-parse", "HEAD")
	landed, err := mergeOneForTest(t, c, repo, "", identity.Name, false)
	if _, copies := ownBase(t, repo, parent, identity, candidate); copies != 2 {
		t.Fatalf("%d leading commits read as copies; want 2: the true one and the one that edits another place", copies)
	}
	t.Logf("merge = (%v, %v)", landed, err)
	got, readErr := os.ReadFile(filepath.Join(repo, "lines.txt"))
	if readErr != nil || string(got) != firstGone {
		t.Fatalf("lines.txt on the branch = %q, %v; want what the branch had: the copy's edit must not land", got, readErr)
	}
	if landed || err == nil || forkspace.GitOut(repo, "rev-parse", "HEAD") != parent {
		t.Fatalf("merge of a fork over a copy that edits another place = (%v, %v)", landed, err)
	}
}

// The branch taking the fork's own task commit is still the refusal it was: that commit binds a task
// this fork lands, so it is never read as a copy, whatever the branch holds.
func TestForkWhoseOwnTaskCommitTheRewrittenParentAlsoHasIsRefused(t *testing.T) {
	var forkCommit string
	after := func(t *testing.T, repo string) {
		ws := forkspace.Workspace(repo, "own-twin")
		forkCommit = forkspace.GitOut(ws, "rev-parse", "HEAD")
		git(t, repo, "fetch", "-q", ws, forkCommit)
		git(t, repo, "cherry-pick", forkCommit)
	}
	repo, identity, c, candidate := rewrittenFork(t, "own-twin", nil, after)
	parent := forkspace.GitOut(repo, "rev-parse", "HEAD")
	landed, err := mergeOneForTest(t, c, repo, "", identity.Name, false)
	if _, copies := ownBase(t, repo, parent, identity, candidate); copies != 2 {
		t.Fatalf("%d leading commits read as copies; want the 2 rewritten ones and not the fork's own", copies)
	}
	if landed || err == nil || !strings.Contains(err.Error(), "reviewed commit is already in main's history") {
		t.Fatalf("merge of a fork whose own commit the branch has = (%v, %v)", landed, err)
	}
}

// The branch reverting one of its rewritten commits changes nothing for the fork: the copy is
// skipped, the fork's own commit lands, and the revert stands.
func TestForkMergesWhenARewrittenCommitWasRevertedOnTheParent(t *testing.T) {
	after := func(t *testing.T, repo string) {
		git(t, repo, "revert", "--no-edit", "HEAD~1")
	}
	repo, identity, c, _ := rewrittenFork(t, "reverted", nil, after)
	landed, err := mergeOneForTest(t, c, repo, "", identity.Name, false)
	if !landed || err != nil {
		t.Fatalf("merge after the parent reverted a rewritten commit = (%v, %v)", landed, err)
	}
	if _, err := os.Stat(filepath.Join(repo, "one.txt")); err == nil {
		t.Fatal("the reverted file came back with the fork")
	}
	if _, err := os.Stat(filepath.Join(repo, "fork.txt")); err != nil {
		t.Fatalf("the fork's file did not land: %v", err)
	}
}

// The review and the merge policy read the fork's own change: not the copies of the branch's
// commits under it, which would name files the fork never touched and hold its merge for them.
func TestReviewOfAForkUnderARewrittenParentReadsOnlyItsOwnChange(t *testing.T) {
	repo, identity, _, _ := rewrittenFork(t, "own-change", nil, nil)
	ws := forkspace.Workspace(repo, identity.Name)
	if err := gitFetchInto(repo, ws, identity.Name); err != nil {
		t.Fatal(err)
	}
	ref := "review/" + identity.Name
	if warns := mustPolicyScan(t, repo, ref); len(warns) != 0 {
		t.Fatalf("the merge policy flags the branch's own commits: %q", warns)
	}
	b, err := readForkBrief(repo, repo, "main", forkLogRange(repo, ref), identity.Name, ref, forkReviewGate{})
	if err != nil {
		t.Fatal(err)
	}
	if len(b.commits) != 1 || b.commits[0].subject != "the fork's work" || b.ins != 1 || b.del != 0 || len(b.blocked) != 0 || len(b.review) != 0 {
		t.Fatalf("brief = %d commits %+v, +%d -%d, blocked %q, review %+v; want the fork's one commit, +1 -0, nothing flagged", len(b.commits), b.commits, b.ins, b.del, b.blocked, b.review)
	}
}

// A fork that was given no task merges with no check of what its rebase lands, so its changes are
// read from where it parts from the branch, copies and all: more is shown, never less.
func TestAForkWithoutTasksIsReadFromWhereItPartsFromTheBranch(t *testing.T) {
	repo := initRepo(t)
	base := forkspace.GitOut(repo, "rev-parse", "HEAD")
	writeFile(t, filepath.Join(repo, "one.txt"), "one\n")
	git(t, repo, "add", "one.txt")
	git(t, repo, "commit", "-qm", "add one")
	ws, err := forkspace.Setup(repo, "taskless")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(ws, "fork.txt"), "fork\n")
	git(t, ws, "add", "fork.txt")
	git(t, ws, "commit", "-qm", "the fork's work")
	rewriteParent(t, repo, base)
	if err := gitFetchInto(repo, ws, "taskless"); err != nil {
		t.Fatal(err)
	}
	if got := forkDiffRange(repo, "review/taskless"); got != "HEAD...review/taskless" {
		t.Fatalf("range = %q; want the whole change since the fork parted from the branch", got)
	}
}
