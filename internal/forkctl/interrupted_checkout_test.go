package forkctl

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/ui"
)

// Git killed during a merge's fast-forward leaves some of the fork's files on the old commit. The next
// merge says so and how to finish, never to commit or stash them, and following it completes the merge.
func TestInterruptedFastForwardIsNotThePersonsOwnEdit(t *testing.T) {
	repo := initRepo(t)
	for _, file := range []string{"a.txt", "b.txt", "mine.txt"} {
		writeTaskFile(t, filepath.Join(repo, file), "old\n")
	}
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-qm", "files")
	ws := setupMergeFork(t, repo, "perf") // adds perf.txt
	for _, file := range []string{"a.txt", "b.txt"} {
		writeTaskFile(t, filepath.Join(ws, file), "from the fork\n")
	}
	writeTaskFile(t, filepath.Join(ws, "new.txt"), "new\n")
	git(t, ws, "add", "-A")
	git(t, ws, "commit", "-qm", "change")
	from, to := forkspace.GitOut(repo, "rev-parse", "HEAD"), forkspace.GitOut(ws, "rev-parse", "HEAD")
	git(t, repo, "fetch", "-q", ws, "refs/heads/perf:refs/heads/review/perf")
	c := &Control{cfg: &config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}}

	// What the killed merge left: its record, two files of three, and no new commit.
	if err := forkspace.WriteMergeCheckout(repo, "perf", forkspace.MergeCheckout{From: from, To: to}); err != nil {
		t.Fatal(err)
	}
	writeTaskFile(t, filepath.Join(repo, "a.txt"), "from the fork\n")
	writeTaskFile(t, filepath.Join(repo, "new.txt"), "new\n")
	lock := filepath.Join(repo, ".git", "index.lock")
	writeTaskFile(t, lock, "")

	code, err := c.ForkMerge([]string{"perf", "--yes"})
	block := requireBlock(t, code, err, ExitCheckoutChanged)
	text := block.Error()
	finish := "git reset --hard " + to
	for _, want := range []string{"An interrupted merge left files in your project", `fork's version: "a.txt". Committing`, "index.lock", finish, "coop fork merge perf"} {
		if !strings.Contains(text, want) {
			t.Errorf("the refusal lacks %q: %s", want, text)
		}
	}
	if strings.Contains(text, "something else") {
		t.Errorf("the refusal names files that hold only the fork's work: %s", text)
	}
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}

	// The index alone can hold the person's only copy of a draft.
	writeTaskFile(t, filepath.Join(repo, "mine.txt"), "staged only\n")
	git(t, repo, "add", "mine.txt")
	writeTaskFile(t, filepath.Join(repo, "mine.txt"), "old\n")
	code, err = c.ForkMerge([]string{"perf", "--yes"})
	text = requireBlock(t, code, err, ExitCheckoutChanged).Error()
	if strings.Contains(text, "reset --hard") || !strings.Contains(text, "staged") || forkspace.GitOut(repo, "show", ":mine.txt") != "staged only" {
		t.Fatalf("recovery would lose the staged draft: %s", text)
	}
	git(t, repo, "reset", "-q", "--", "mine.txt")

	// An edit that is not the fork's, in a tracked file or at a path the fork adds, is named first.
	writeTaskFile(t, filepath.Join(repo, "mine.txt"), "my edit\n")
	writeTaskFile(t, filepath.Join(repo, "perf.txt"), "my notes\n")
	code, err = c.ForkMerge([]string{"perf", "--yes"})
	if text := requireBlock(t, code, err, ExitCheckoutChanged).Error(); !strings.Contains(text, `replaces them: "mine.txt" and "perf.txt"`) {
		t.Errorf("the refusal does not name the person's files: %s", text)
	}
	git(t, repo, "checkout", "mine.txt")
	if err := os.Remove(filepath.Join(repo, "perf.txt")); err != nil {
		t.Fatal(err)
	}

	git(t, repo, strings.Fields(finish)[1:]...)
	if code, err := c.ForkMerge([]string{"perf", "--yes"}); code != 0 || err != nil || pathExists(ws) {
		t.Fatalf("merge after finishing = (%d, %v), fork still there: %v", code, err, pathExists(ws))
	}
	if forkspace.GitOut(repo, "rev-parse", "HEAD") != to || gitDirty(repo) {
		t.Fatal("the finished merge did not leave the project on the fork's commit")
	}
}

// After the fork's commit is replaced, finishing the old move would put the replaced one on the branch.
// The files go back instead. A fork that only added commits still finishes with the recorded one.
func TestInterruptedMergeOfAReplacedCommitPutsTheFilesBack(t *testing.T) {
	repo := initRepo(t)
	for _, file := range []string{"a.txt", "b.txt", "mine.txt"} {
		writeTaskFile(t, filepath.Join(repo, file), "old\n")
	}
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-qm", "files")
	ws := setupMergeFork(t, repo, "perf") // adds perf.txt
	writeTaskFile(t, filepath.Join(ws, "a.txt"), "first version\n")
	writeTaskFile(t, filepath.Join(ws, "b.txt"), "first version\n")
	git(t, ws, "commit", "-qam", "change")
	from, to := forkspace.GitOut(repo, "rev-parse", "HEAD"), forkspace.GitOut(ws, "rev-parse", "HEAD")
	git(t, repo, "fetch", "-q", ws, "refs/heads/perf:refs/heads/review/perf")
	c := &Control{cfg: &config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}}
	if err := forkspace.WriteMergeCheckout(repo, "perf", forkspace.MergeCheckout{From: from, To: to}); err != nil {
		t.Fatal(err)
	}
	writeTaskFile(t, filepath.Join(repo, "a.txt"), "first version\n")
	writeTaskFile(t, filepath.Join(repo, "perf.txt"), "perf\n")
	refuse := func() string {
		t.Helper()
		code, err := c.ForkMerge([]string{"perf", "--yes"})
		return requireBlock(t, code, err, ExitCheckoutChanged).Error()
	}

	writeTaskFile(t, filepath.Join(ws, "more.txt"), "more\n")
	git(t, ws, "add", "-A")
	git(t, ws, "commit", "-qm", "more")
	if text := refuse(); !strings.Contains(text, "git reset --hard "+to) {
		t.Fatalf("a fork with one more commit cannot finish: %s", text)
	}

	git(t, ws, "reset", "-q", "--soft", from)
	writeTaskFile(t, filepath.Join(ws, "a.txt"), "second version\n")
	git(t, ws, "commit", "-qam", "another way")
	head := forkspace.GitOut(ws, "rev-parse", "HEAD")
	writeTaskFile(t, filepath.Join(repo, "mine.txt"), "my edit\n")
	text := refuse()
	for _, want := range []string{`since replaced: "a.txt".`, `files back replaces them: "mine.txt".`, "git reset --hard HEAD", "-- perf.txt | git -C ", "coop fork merge perf"} {
		if !strings.Contains(text, want) {
			t.Errorf("the refusal lacks %q: %s", want, text)
		}
	}
	if strings.Contains(text, to) {
		t.Errorf("the refusal names the replaced commit: %s", text)
	}
	if want := `they hold the replaced version. The merge added them, unless you did: "perf.txt".`; !strings.Contains(text, want) {
		t.Errorf("the refusal does not say that perf.txt can be the person's: %s", text)
	}

	// The printed commands do the same from a subfolder that has a file of the same name.
	sub := filepath.Join(repo, "sub")
	writeTaskFile(t, filepath.Join(sub, "perf.txt"), "mine\n")
	for _, command := range refusedCommands(t, c, " apply ", "git reset") {
		shell := exec.Command("sh", "-c", command)
		shell.Dir = sub
		if out, err := shell.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v: %s", command, err, out)
		}
	}
	if pathExists(filepath.Join(repo, "perf.txt")) || !pathExists(filepath.Join(sub, "perf.txt")) {
		t.Fatal("the printed command did not remove the merge's file, and only it")
	}
	if err := os.RemoveAll(sub); err != nil {
		t.Fatal(err)
	}
	if code, err := c.ForkMerge([]string{"perf", "--yes"}); code != 0 || err != nil {
		t.Fatalf("merge after putting the files back = (%d, %v)", code, err)
	}
	if forkspace.GitOut(repo, "rev-parse", "HEAD") != head || gitDirty(repo) {
		t.Fatal("the merge did not land the fork's present commit")
	}
}

// refusedCommands is the commands with one of these words that the refusal of merging perf prints.
func refusedCommands(t *testing.T, c *Control, words ...string) (commands []string) {
	t.Helper()
	code, err := c.ForkMerge([]string{"perf", "--yes"})
	for _, row := range requireBlock(t, code, err, ExitCheckoutChanged).Rows {
		if slices.ContainsFunc(words, func(word string) bool { return strings.Contains(row[1], word) }) {
			commands = append(commands, row[1])
		}
	}
	if len(commands) != len(words) {
		t.Fatalf("commands with %q = %q", words, commands)
	}
	return commands
}

// A box can put a link in place of a folder after the refusal printed its command, which then deletes
// nothing: the next refusal names what is left. Names with wildcards mean themselves.
func TestInterruptedMergeCleanupStaysInTheProject(t *testing.T) {
	repo := initRepo(t)
	writeTaskFile(t, filepath.Join(repo, "a.txt"), "old\n")
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-qm", "files")
	ws := setupMergeFork(t, repo, "perf")
	for _, dir := range []string{ws, repo} {
		writeTaskFile(t, filepath.Join(dir, "new/key.txt"), "new\n")
		writeTaskFile(t, filepath.Join(dir, "names/a*.txt"), "new\n")
	}
	mine := filepath.Join(repo, "names/ab.txt")
	writeTaskFile(t, mine, "mine\n")
	writeTaskFile(t, filepath.Join(ws, "a.txt"), "first version\n")
	git(t, ws, "add", "-A")
	git(t, ws, "commit", "-qm", "change")
	from, to := forkspace.GitOut(repo, "rev-parse", "HEAD"), forkspace.GitOut(ws, "rev-parse", "HEAD")
	git(t, repo, "fetch", "-q", ws, "refs/heads/perf:refs/heads/review/perf")
	if err := forkspace.WriteMergeCheckout(repo, "perf", forkspace.MergeCheckout{From: from, To: to}); err != nil {
		t.Fatal(err)
	}
	writeTaskFile(t, filepath.Join(repo, "a.txt"), "first version\n")
	git(t, ws, "commit", "-q", "--amend", "-m", "another")
	c := &Control{cfg: &config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}}
	command := refusedCommands(t, c, "new/key.txt")[0]

	outside := t.TempDir()
	writeTaskFile(t, filepath.Join(outside, "key.txt"), "outside\n")
	if err := os.RemoveAll(filepath.Join(repo, "new")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(repo, "new")); err != nil {
		t.Fatal(err)
	}
	out, _ := exec.Command("sh", "-c", command).CombinedOutput()
	if !pathExists(filepath.Join(outside, "key.txt")) || !pathExists(mine) {
		t.Fatalf("%s deleted a file that is not the merge's: %s", command, out)
	}
	command = refusedCommands(t, c, " apply ")[0]
	out, _ = exec.Command("sh", "-c", command).CombinedOutput()
	if !pathExists(filepath.Join(outside, "key.txt")) || !pathExists(mine) {
		t.Fatalf("%s deleted a file that is not the merge's: %s", command, out)
	}
	if pathExists(filepath.Join(repo, "names/a*.txt")) {
		t.Fatalf("%s left the merge's file: %s", command, out)
	}
}

// The printed command removes the files the merge wrote, also ones the project ignores. When something
// else has the place of one by then, it stays, with whatever is beside it.
func TestInterruptedMergeCleanupRemovesOnlyTheMergesFiles(t *testing.T) {
	type test struct {
		name  string
		added string                                // new.log is ignored
		swap  func(t *testing.T, repo, file string) // after the command was printed
		stays string                                // "" when the command removes the merge's file
	}
	folder := func(t *testing.T, repo, file string) {
		writeTaskFile(t, filepath.Join(file, "mine.txt"), "mine\n")
	}
	edit := func(t *testing.T, repo, file string) { writeTaskFile(t, file, "mine\n") }
	link := func(t *testing.T, repo, file string) {
		writeTaskFile(t, filepath.Join(repo, "mine.txt"), "mine\n")
		if err := os.Symlink("mine.txt", file); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []test{
		{"unchanged", "new.txt", nil, ""},
		{"unchanged and ignored", "new.log", nil, ""},
		{"a folder in its place", "new.txt", folder, "new.txt/mine.txt"},
		{"an ignored folder in its place", "new.log", folder, "new.log/mine.txt"},
		{"edited", "new.txt", edit, "new.txt"},
		{"a link in its place", "new.txt", link, "new.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := initRepo(t)
			writeTaskFile(t, filepath.Join(repo, "a.txt"), "old\n")
			writeTaskFile(t, filepath.Join(repo, ".gitignore"), "*.log\n")
			git(t, repo, "add", "-A")
			git(t, repo, "commit", "-qm", "files")
			ws := setupMergeFork(t, repo, "perf")
			writeTaskFile(t, filepath.Join(ws, "a.txt"), "first version\n")
			writeTaskFile(t, filepath.Join(ws, tc.added), "new\n")
			git(t, ws, "add", "-Af")
			git(t, ws, "commit", "-qm", "change")
			from, to := forkspace.GitOut(repo, "rev-parse", "HEAD"), forkspace.GitOut(ws, "rev-parse", "HEAD")
			git(t, repo, "fetch", "-q", ws, "refs/heads/perf:refs/heads/review/perf")
			if err := forkspace.WriteMergeCheckout(repo, "perf", forkspace.MergeCheckout{From: from, To: to}); err != nil {
				t.Fatal(err)
			}
			writeTaskFile(t, filepath.Join(repo, "a.txt"), "first version\n")
			file, bystander := filepath.Join(repo, tc.added), filepath.Join(repo, "other.log")
			writeTaskFile(t, file, "new\n")
			writeTaskFile(t, bystander, "mine\n")
			git(t, ws, "commit", "-q", "--amend", "-m", "another")

			command := refusedCommands(t, &Control{cfg: &config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}}, tc.added)[0]
			if tc.swap != nil {
				if err := os.Remove(file); err != nil {
					t.Fatal(err)
				}
				tc.swap(t, repo, file)
			}
			out, err := exec.Command("sh", "-c", command).CombinedOutput()
			if tc.stays == "" && (err != nil || pathExists(file)) {
				t.Errorf("%s left the merge's file: %v: %s", command, err, out)
			}
			if tc.stays != "" && (err == nil || readLanded(t, filepath.Join(repo, tc.stays)) != "mine\n") {
				t.Errorf("%s = %v, and did not keep %s: %s", command, err, tc.stays, out)
			}
			if !pathExists(bystander) {
				t.Errorf("%s removed another ignored file: %s", command, out)
			}
		})
	}
}

// Git can be killed when it has written only files the fork adds. The next merge still says that co:op
// wrote them, and its commands lead to a finished merge.
func TestInterruptedMergeThatWroteOnlyNewFiles(t *testing.T) {
	setup := func(t *testing.T) (repo, ws string, c *Control) {
		t.Helper()
		repo = initRepo(t)
		writeTaskFile(t, filepath.Join(repo, "z.txt"), "old\n")
		git(t, repo, "add", "-A")
		git(t, repo, "commit", "-qm", "files")
		ws = setupMergeFork(t, repo, "perf")
		writeTaskFile(t, filepath.Join(ws, "new/a.txt"), "new\n")
		writeTaskFile(t, filepath.Join(ws, "z.txt"), "first version\n")
		git(t, ws, "add", "-A")
		git(t, ws, "commit", "-qm", "change")
		from, to := forkspace.GitOut(repo, "rev-parse", "HEAD"), forkspace.GitOut(ws, "rev-parse", "HEAD")
		git(t, repo, "fetch", "-q", ws, "refs/heads/perf:refs/heads/review/perf")
		if err := forkspace.WriteMergeCheckout(repo, "perf", forkspace.MergeCheckout{From: from, To: to}); err != nil {
			t.Fatal(err)
		}
		writeTaskFile(t, filepath.Join(repo, "new/a.txt"), "new\n")
		return repo, ws, &Control{cfg: &config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}}
	}
	refuse := func(t *testing.T, c *Control) *ui.UsageError {
		t.Helper()
		code, err := c.ForkMerge([]string{"perf", "--yes"})
		block := requireBlock(t, code, err, ExitCheckoutChanged)
		if text := block.Error(); block.Headline != "An interrupted merge left files in your project" || !strings.Contains(text, `"new/a.txt"`) {
			t.Fatalf("the refusal does not say that co:op wrote new/a.txt: %s", text)
		}
		return block
	}
	run := func(t *testing.T, repo, command string) {
		t.Helper()
		shell := exec.Command("sh", "-c", command)
		shell.Dir = repo
		if out, err := shell.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v: %s", command, err, out)
		}
	}
	finish := func(t *testing.T, repo, ws string, c *Control) {
		t.Helper()
		head := forkspace.GitOut(ws, "rev-parse", "HEAD")
		if code, err := c.ForkMerge([]string{"perf", "--yes"}); code != 0 || err != nil {
			t.Fatalf("merge = (%d, %v)", code, err)
		}
		if forkspace.GitOut(repo, "rev-parse", "HEAD") != head || gitDirty(repo) {
			t.Fatal("the merge did not leave the project on the fork's commit")
		}
	}

	t.Run("the fork is unchanged", func(t *testing.T) {
		repo, ws, c := setup(t)
		refuse(t, c)
		run(t, repo, refusedCommands(t, c, "git reset")[0])
		finish(t, repo, ws, c)
	})
	t.Run("the fork replaced the commit", func(t *testing.T) {
		repo, ws, c := setup(t)
		git(t, ws, "reset", "-q", "--soft", "HEAD~1")
		git(t, ws, "commit", "-qm", "another")
		if text := refuse(t, c).Error(); strings.Contains(text, "git reset") {
			t.Errorf("no tracked file changed, and the refusal resets them: %s", text)
		}
		command := refusedCommands(t, c, " apply ")[0]
		run(t, repo, command)
		finish(t, repo, ws, c)
	})
	t.Run("the person changed another file", func(t *testing.T) {
		repo, ws, c := setup(t)
		git(t, ws, "commit", "-q", "--amend", "-m", "another")
		writeTaskFile(t, filepath.Join(repo, "z.txt"), "mine\n")
		if text := refuse(t, c).Error(); !strings.Contains(text, `replaces them: "z.txt"`) || !strings.Contains(text, "Copy what you need") {
			t.Errorf("the refusal does not name the person's file: %s", text)
		}
	})
	t.Run("the file is the person's own", func(t *testing.T) {
		repo, _, c := setup(t)
		mine := filepath.Join(repo, "new/a.txt")
		writeTaskFile(t, mine, "mine\n")
		var code int
		var err error
		said := captureStderr(t, func() { code, err = c.ForkMerge([]string{"perf", "--yes"}) })
		if err != nil {
			said += err.Error()
		}
		if code == 0 || strings.Contains(said, "interrupted") || !strings.Contains(said, "already has as untracked files") || readLanded(t, mine) != "mine\n" {
			t.Errorf("merge = (%d, %v): %s", code, err, said)
		}
	})
}

// Git removes a file before it writes the new version, and can be killed between the two. A half-written
// file cannot be told from the person's edit, and stays theirs.
func TestInterruptedMergeThatRemovedItsFirstFile(t *testing.T) {
	const headline = "An interrupted merge left files in your project"
	for _, tc := range []struct {
		name     string
		replaced bool   // the fork no longer has the commit
		command  string // "" when the merge is not called interrupted
		damage   func(t *testing.T, repo string)
	}{
		{"the fork is unchanged", false, "git reset --hard ", nil},
		{"the fork replaced the commit", true, "git reset --hard HEAD", nil},
		{"half written", false, "", func(t *testing.T, repo string) { writeTaskFile(t, filepath.Join(repo, "a.txt"), "first ver") }},
		{"a file the merge does not change", false, "", func(t *testing.T, repo string) {
			git(t, repo, "checkout", "a.txt")
			if err := os.Remove(filepath.Join(repo, "mine.txt")); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := initRepo(t)
			for _, file := range []string{"a.txt", "mine.txt"} {
				writeTaskFile(t, filepath.Join(repo, file), "old\n")
			}
			git(t, repo, "add", "-A")
			git(t, repo, "commit", "-qm", "files")
			ws := setupMergeFork(t, repo, "perf")
			writeTaskFile(t, filepath.Join(ws, "a.txt"), "first version\n")
			git(t, ws, "commit", "-qam", "change")
			from, to := forkspace.GitOut(repo, "rev-parse", "HEAD"), forkspace.GitOut(ws, "rev-parse", "HEAD")
			git(t, repo, "fetch", "-q", ws, "refs/heads/perf:refs/heads/review/perf")
			if err := forkspace.WriteMergeCheckout(repo, "perf", forkspace.MergeCheckout{From: from, To: to}); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(filepath.Join(repo, "a.txt")); err != nil {
				t.Fatal(err)
			}
			if tc.replaced {
				git(t, ws, "commit", "-q", "--amend", "-m", "another")
			}
			if tc.damage != nil {
				tc.damage(t, repo)
			}
			c := &Control{cfg: &config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}}
			code, err := c.ForkMerge([]string{"perf", "--yes"})
			block := requireBlock(t, code, err, ExitCheckoutChanged)
			if tc.command == "" {
				if block.Headline != "Your working tree has uncommitted changes" {
					t.Fatalf("the person's change is called a merge's: %s", block.Error())
				}
				return
			}
			if text := block.Error(); block.Headline != headline || !strings.Contains(text, `"a.txt"`) || strings.Contains(text, "something else") || strings.Contains(text, "Copy what you need") {
				t.Fatalf("the refusal does not say that a.txt is missing: %s", text)
			}
			command := refusedCommands(t, c, tc.command)[0]
			git(t, repo, strings.Fields(command)[1:]...)
			head := forkspace.GitOut(ws, "rev-parse", "HEAD")
			if code, err := c.ForkMerge([]string{"perf", "--yes"}); code != 0 || err != nil {
				t.Fatalf("merge after %s = (%d, %v)", command, code, err)
			}
			if forkspace.GitOut(repo, "rev-parse", "HEAD") != head || gitDirty(repo) {
				t.Fatal("the merge did not leave the project on the fork's commit")
			}
		})
	}
}

// With too many added files for one command, the refusal gives the command that lists them.
func TestInterruptedMergeListsManyAddedFiles(t *testing.T) {
	repo := initRepo(t)
	writeTaskFile(t, filepath.Join(repo, "a.txt"), "old\n")
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-qm", "files")
	ws := setupMergeFork(t, repo, "perf")
	writeTaskFile(t, filepath.Join(ws, "a.txt"), "first version\n")
	var added []string
	for i := range 30 {
		name := fmt.Sprintf("new/file-%02d.txt", i)
		added = append(added, name)
		writeTaskFile(t, filepath.Join(ws, name), "new\n")
		writeTaskFile(t, filepath.Join(repo, name), "new\n")
	}
	git(t, ws, "add", "-A")
	git(t, ws, "commit", "-qm", "change")
	from, to := forkspace.GitOut(repo, "rev-parse", "HEAD"), forkspace.GitOut(ws, "rev-parse", "HEAD")
	git(t, repo, "fetch", "-q", ws, "refs/heads/perf:refs/heads/review/perf")
	if err := forkspace.WriteMergeCheckout(repo, "perf", forkspace.MergeCheckout{From: from, To: to}); err != nil {
		t.Fatal(err)
	}
	writeTaskFile(t, filepath.Join(repo, "a.txt"), "first version\n")
	git(t, ws, "commit", "-q", "--amend", "-m", "another")

	list := exec.Command("sh", "-c", refusedCommands(t, &Control{cfg: &config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}}, "git diff")[0])
	list.Dir = filepath.Join(repo, "new")
	out, err := list.Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range added {
		if !strings.Contains(string(out), name+"\n") {
			t.Errorf("the listing lacks %s: %s", name, out)
		}
	}
}

// A record left behind never turns the person's own edit into a merge's.
func TestOwnEditAfterAMergeRecordIsStillTheirs(t *testing.T) {
	repo := initRepo(t)
	ws := setupMergeFork(t, repo, "perf")
	from, to := forkspace.GitOut(repo, "rev-parse", "HEAD"), forkspace.GitOut(ws, "rev-parse", "HEAD")
	git(t, repo, "fetch", "-q", ws, "refs/heads/perf:refs/heads/review/perf")
	if err := forkspace.WriteMergeCheckout(repo, "perf", forkspace.MergeCheckout{From: from, To: to}); err != nil {
		t.Fatal(err)
	}
	writeTaskFile(t, filepath.Join(repo, "README.md"), "my edit\n")
	c := &Control{cfg: &config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}}
	code, err := c.ForkMerge([]string{"perf", "--yes"})
	if block := requireBlock(t, code, err, ExitCheckoutChanged); block.Headline != "Your working tree has uncommitted changes" {
		t.Fatalf("headline = %q", block.Headline)
	}
}

// A fast-forward Git refuses by itself leaves no record: nothing was interrupted.
func TestRefusedFastForwardLeavesNoRecord(t *testing.T) {
	repo := initRepo(t)
	ws := setupMergeFork(t, repo, "perf") // adds perf.txt
	from, to := forkspace.GitOut(repo, "rev-parse", "HEAD"), forkspace.GitOut(ws, "rev-parse", "HEAD")
	git(t, repo, "fetch", "-q", ws, "refs/heads/perf:refs/heads/review/perf")
	writeTaskFile(t, filepath.Join(repo, "perf.txt"), "my notes\n")
	if err := fastForward(repo, ws, "perf", from, to, forkspace.SparseCheckout{}); err == nil || !strings.Contains(err.Error(), "nothing landed") {
		t.Fatalf("fast-forward over an untracked file = %v", err)
	}
	if _, kept, err := forkspace.ReadMergeCheckout(repo, "perf"); kept || err != nil {
		t.Fatalf("the refused fast-forward left its record: %v, %v", kept, err)
	}
}
