package forkctl

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
	"github.com/AndrewDryga/coop/internal/ui"
)

// shallowParentRepo is a project that is a `git clone --depth 1` of a three-commit repository: it
// lacks the first two commits, as a real shallow clone does.
func shallowParentRepo(t *testing.T) string {
	t.Helper()
	src := initRepo(t)
	for _, name := range []string{"two.txt", "three.txt"} {
		writeTaskFile(t, filepath.Join(src, name), name+"\n")
		git(t, src, "add", name)
		git(t, src, "commit", "-qm", "add "+name)
	}
	clone, _ := gitrepo.ShallowClone(t, src, 1)
	repo, err := filepath.EvalSymlinks(clone)
	if err != nil {
		t.Fatal(err)
	}
	git(t, repo, "config", "user.email", "t@t")
	git(t, repo, "config", "user.name", "t")
	if out, err := observed(repo, "rev-parse", "--is-shallow-repository"); err != nil || out != "true" {
		t.Fatalf("fixture is not shallow: %q, %v", out, err)
	}
	return repo
}

func commitFile(t *testing.T, dir, path, text, message string) string {
	t.Helper()
	writeTaskFile(t, filepath.Join(dir, path), text)
	git(t, dir, "add", "--", path)
	git(t, dir, "commit", "-qm", message)
	return forkspace.GitOut(dir, "rev-parse", "HEAD")
}

// An isolated fork of a shallow clone is still refused, as before, but with the reason and a way
// on instead of "resolve raw audit commit <sha>" (results/forks.md, F1 and F2). With full history
// the same fork merges, and the same duplicate gets the reviewed-change refusal.
func TestIsolatedForkOfAShallowCloneIsRefusedByItsReason(t *testing.T) {
	work := func(t *testing.T, ws, id string) {
		commitFile(t, ws, "feature.txt", "feature\n", "add feature\n\nCoop-Task: "+id)
	}
	for _, parentHas := range []bool{false, true} {
		for _, shallow := range []bool{true, false} {
			repo := initRepo(t)
			if shallow {
				repo = shallowParentRepo(t)
			}
			repo, _, _, identity, c := prepareForkTaskCandidateIn(t, repo, "iso", true, work, nil)
			if parentHas {
				commitFile(t, repo, "feature.txt", "feature\n", "the same change, made by hand")
			} else {
				commitFile(t, repo, "parent.txt", "parent\n", "parent moves on")
			}
			before := forkspace.GitOut(repo, "rev-parse", "HEAD")
			landed, err := mergeOneForTest(t, c, repo, "", identity.Name, false)
			msg := ""
			if err != nil {
				msg = err.Error()
			}
			switch {
			case shallow:
				if landed || !strings.Contains(msg, "co:op cannot read fork iso's whole history") || !strings.Contains(msg, "git fetch --unshallow") ||
					!strings.Contains(msg, "coop fork rm iso --force") || strings.Contains(msg, "resolve raw audit") || strings.Contains(msg, "could not check") {
					t.Errorf("merge from a shallow parent (parent has the commit: %v) = %v, %v; want the shallow refusal", parentHas, landed, err)
				}
				if forkspace.GitOut(repo, "rev-parse", "HEAD") != before {
					t.Error("the shallow refusal moved the parent")
				}
			case parentHas:
				if landed || !strings.Contains(msg, "reviewed change would land changed") {
					t.Errorf("full-history control with the commit on main = %v, %v", landed, err)
				}
			default:
				if !landed || err != nil {
					t.Errorf("full-history control = %v, %v; want it landed", landed, err)
				}
			}
		}
	}
}

// An ordinary fork of a shallow clone is shallow too. Its merge says so truthfully; it never says to
// delete the shallow file or a line of it, which leaves the fork without the commits that file
// stands in for (results/forks.md, F3). The way on it names is a new fork from a checkout with the
// full history, never a fetch in this fork: a fetch there runs the transport programs its agent's
// config names. Run as printed, in the checkout, the way on starts none of the planted programs and
// ends in a fork that is not shallow.
func TestOrdinaryForkOfAShallowCloneIsRefusedTruthfully(t *testing.T) {
	repo := shallowParentRepo(t)
	ws, err := forkspace.Setup(repo, "s")
	if err != nil {
		t.Fatal(err)
	}
	commitFile(t, ws, "feature.txt", "feature\n", "add feature")
	ran := gitrepo.PlantTransportPrograms(t, ws)
	before := forkspace.GitOut(repo, "rev-parse", "HEAD")
	landed, err := mergeOneForTest(t, &Control{}, repo, "", "s", false)
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	for _, want := range []string{"made from a shallow clone", "git fetch --unshallow", "start a new fork from your checkout", "from a full clone"} {
		if !strings.Contains(msg, want) {
			t.Errorf("refusal lacks %q", want)
		}
	}
	for _, never := range []string{"rm /", "Remove", "remove the", "never shallow", "written in the fork", ws} {
		if strings.Contains(msg, never) {
			t.Errorf("refusal says %q", never)
		}
	}
	if landed || err == nil || forkspace.GitOut(repo, "rev-parse", "HEAD") != before {
		t.Fatalf("merge of an ordinary fork of a shallow clone = %v, %v\n%s", landed, err, msg)
	}

	var refusal *ui.UsageError
	if !errors.As(err, &refusal) {
		t.Fatalf("refusal is %T, want a *ui.UsageError: %v", err, err)
	}
	for _, row := range refusal.Rows {
		// A row with a <placeholder> is filled in by the person, not run as printed.
		if strings.HasPrefix(row[1], "git ") && !strings.Contains(row[1], "<") {
			if out, runErr := gitrepo.RunPrinted(t, repo, row[1]); runErr != nil {
				t.Errorf("printed %q: %v\n%s", row[1], runErr, out)
			}
		}
	}
	if got := ran(); len(got) != 0 {
		t.Fatalf("the printed way on ran the fork's planted %v", got)
	}
	fresh, err := forkspace.Setup(repo, "s2")
	if err != nil {
		t.Fatal(err)
	}
	if err := RefuseShallowFork(fresh, "s2"); err != nil {
		t.Fatalf("a new fork after the printed way on is still refused: %v", err)
	}
	if got := ran(); len(got) != 0 {
		t.Fatalf("starting the new fork ran the old fork's planted %v", got)
	}
	// The plant is real: a fetch in the old fork, as Coop used to print it, runs its upload-pack.
	// The other planted programs cannot run over this file-transport origin (PlantTransportPrograms).
	oldAdvice := ui.ShellLine(slices.Concat([]string{"git", "-C", ws}, forkspace.GitHardening, []string{"fetch", "--unshallow"}))
	if out, _ := gitrepo.RunPrinted(t, repo, oldAdvice); !slices.Contains(ran(), "remote.origin.uploadpack") {
		t.Fatalf("a fetch in the fork ran %v, want its planted upload-pack: the checks above prove nothing\n%s", ran(), out)
	}
}

// A person who deleted the shallow file of a fork of a shallow clone left it without the commits
// the file stood in for. Its merge never reports success with commits left behind: it lands
// exactly the fork's work, or refuses.
func TestOrdinaryForkWithoutItsShallowFileNeverMergesEmpty(t *testing.T) {
	work := func(t *testing.T, ws, id string) {
		commitFile(t, ws, "feature.txt", "feature\n", "add feature\n\nCoop-Task: "+id)
	}
	repo, ws, _, identity, c := prepareForkTaskCandidateIn(t, shallowParentRepo(t), "s", false, work, nil)
	if err := os.Remove(filepath.Join(ws, ".git", "shallow")); err != nil {
		t.Fatal(err)
	}
	before := forkspace.GitOut(repo, "rev-parse", "HEAD")
	landed, err := mergeOneForTest(t, c, repo, "", identity.Name, false)
	if landed {
		if !pathExists(filepath.Join(repo, "feature.txt")) {
			t.Fatal("merge reported success without the fork's work")
		}
		return
	}
	if err == nil || forkspace.GitOut(repo, "rev-parse", "HEAD") != before {
		t.Fatalf("merge = %v, %v", landed, err)
	}
}
