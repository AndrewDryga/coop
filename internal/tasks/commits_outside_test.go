package tasks

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

// importCommits makes one commit per entry of parents, each entry naming its parents by index, and
// returns their IDs. date gives each one's committer time.
func importCommits(t *testing.T, repo string, parents [][]int, date func(int) int) []string {
	t.Helper()
	var in strings.Builder
	for i, from := range parents {
		fmt.Fprintf(&in, "commit refs/heads/c%d\nmark :%d\ncommitter t <t@t> %d +0000\ndata 1\n%c\n", i, i+1, date(i), 'a'+i%26)
		for j, parent := range from {
			fmt.Fprintf(&in, "%s :%d\n", []string{"from", "merge"}[min(j, 1)], parent+1)
		}
		in.WriteString("\n")
	}
	for i := range parents {
		fmt.Fprintf(&in, "get-mark :%d\n", i+1)
	}
	cmd := exec.Command("git", gitArgs(repo, []string{"fast-import", "--quiet", "--force"})...)
	cmd.Stdin = strings.NewReader(in.String())
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("fast-import: %v\n%s", err, out)
	}
	return strings.Fields(string(out))
}

// The commits a fork adds are what the read limit counts: a project whose own history is longer than
// the limit still has its fork read, and a planted history on the fork's side still stops.
func TestCommitsOutsideCountOnlyWhatTheTwoSidesAdd(t *testing.T) {
	repo, _ := gitRepo(t)
	const project = 2000
	var parents [][]int
	for i := range project {
		parents = append(parents, []int{i - 1}[:min(i, 1)])
	}
	forkBase := project - 5
	parents = append(parents, []int{forkBase}, []int{project}) // the fork's two commits
	ids := importCommits(t, repo, parents, func(i int) int { return 1_700_000_000 + i })
	head, fork := ids[project-1], ids[project+1]
	outside, err := rawCommitsOutsideLimit(repo, head, fork, 40, 40, 1<<20)
	if err != nil || len(outside) != 2 || outside[0].sha != fork || outside[1].firstParent != ids[forkBase] {
		t.Fatalf("the fork's commits = %v, %v; want its two", outside, err)
	}
	if inside, err := rawCommitsOutsideLimit(repo, head, ids[forkBase], 40, 40, 1<<20); err != nil || len(inside) != 0 {
		t.Fatalf("a commit in the history = %v, %v; want nothing outside", inside, err)
	}
	if _, err := rawCommitsOutsideLimit(repo, ids[0], head, 40, 40, 1<<20); err == nil || !strings.Contains(err.Error(), "exceeds 40") {
		t.Fatalf("a planted long history was read whole: %v", err)
	}
}

// Whatever the shape of the two histories and whatever dates a box gave its commits, the answer is
// the one that reading both histories whole gives.
func TestCommitsOutsideMatchesTheWholeHistories(t *testing.T) {
	repo, _ := gitRepo(t)
	random := rand.New(rand.NewPCG(1, 2))
	for round := range 4 {
		n := 25 + random.IntN(15)
		parents := make([][]int, n)
		for i := 1; i < n; i++ {
			for range random.IntN(3) + min(1, random.IntN(12)) {
				if parent := max(0, i-1-random.IntN(8)*random.IntN(4)); !slices.Contains(parents[i], parent) {
					parents[i] = append(parents[i], parent)
				}
			}
		}
		date := func(i int) int { return 1_700_000_000 + i }
		if round%2 == 1 {
			dates := random.Perm(n)
			date = func(i int) int { return 1_700_000_000 + dates[i] }
		}
		ids := importCommits(t, repo, parents, date)
		history := make([]map[int]bool, n) // each commit's whole history, itself included
		for i, from := range parents {
			history[i] = map[int]bool{i: true}
			for _, parent := range from {
				maps.Copy(history[i], history[parent])
			}
		}
		batch, err := openAuditCommitBatch(repo)
		if err != nil {
			t.Fatal(err)
		}
		for below := range n {
			for head := range n {
				var want, got []string
				for i := range history[head] {
					if !history[below][i] {
						want = append(want, ids[i])
					}
				}
				outside, err := batch.commitsOutside(ids[below], ids[head], n, 3*n, 1<<20)
				if err != nil {
					t.Fatal(err)
				}
				for _, commit := range outside {
					got = append(got, commit.sha)
				}
				slices.Sort(want)
				slices.Sort(got)
				if !slices.Equal(got, want) {
					t.Fatalf("round %d: commits of %d outside %d = %v, want %v", round, head, below, got, want)
				}
			}
		}
		if err := batch.close(); err != nil {
			t.Fatal(err)
		}
	}
}

// A box can leave many separate roots over a long history. One search from
// each would make every check cost their number times the history.
func BenchmarkOutsideSettled(b *testing.B) {
	for _, roots := range []int{1, settledRoots} {
		b.Run(fmt.Sprintf("roots=%d", roots), func(b *testing.B) {
			walk := outsideWalk{nodes: map[string]*outsideCommit{}}
			add := func(sha string, below, expanded bool, parents ...string) {
				node := &outsideCommit{below: below, expanded: expanded, commit: rawReachableAuditCommit{sha: sha, parentIDs: parents}}
				walk.nodes[sha] = node
				if expanded {
					walk.order = append(walk.order, node)
				} else {
					walk.pending = append(walk.pending, node)
				}
			}
			const history = 50000
			for i := range history {
				add(fmt.Sprint(i), true, true, fmt.Sprint(i+1))
			}
			add(fmt.Sprint(history), true, false)
			for i := range roots {
				add(fmt.Sprint("fork", i), false, true, fmt.Sprint(i))
			}
			for b.Loop() {
				if !walk.settled() {
					b.Fatal("not settled")
				}
			}
		})
	}
}
