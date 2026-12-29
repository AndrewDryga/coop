package forkctl

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
)

// sparseProject is a project with folders app and docs, and fork perf, which changes a file in each and
// adds docs/new.md. set runs after the fork exists: the project's sparse checkout is made there.
func sparseProject(t *testing.T, set ...string) (repo, ws string, c *Control) {
	t.Helper()
	repo = initRepo(t)
	for _, file := range []string{"app/main.txt", "docs/guide.md"} {
		writeTaskFile(t, filepath.Join(repo, file), "old\n")
	}
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-qm", "files")
	ws = setupMergeFork(t, repo, "perf") // adds perf.txt
	for _, file := range []string{"app/main.txt", "docs/guide.md", "docs/new.md"} {
		writeTaskFile(t, filepath.Join(ws, file), "from the fork\n")
	}
	git(t, ws, "add", "-A")
	git(t, ws, "commit", "-qm", "change")
	if len(set) > 0 {
		git(t, repo, append([]string{"sparse-checkout", "set"}, set...)...)
	}
	return repo, ws, &Control{cfg: &config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}}
}

// reviewAtTerminal is whether a person can read what reviews say.
func reviewAtTerminal(t *testing.T, person bool) {
	t.Helper()
	before := personReadsReview
	personReadsReview = func() bool { return person }
	t.Cleanup(func() { personReadsReview = before })
}

// inFolder is which of the fork's three changed files are in the project's folder.
func inFolder(repo string) string {
	var present []string
	for _, file := range []string{"app/main.txt", "docs/guide.md", "docs/new.md"} {
		if pathExists(filepath.Join(repo, file)) {
			present = append(present, file)
		}
	}
	return strings.Join(present, " ")
}

const allFiles = "app/main.txt docs/guide.md docs/new.md"

func mergePerf(t *testing.T, c *Control, repo, ws string, options ...string) string {
	t.Helper()
	tip := forkspace.GitOut(ws, "rev-parse", "HEAD")
	var code int
	var err error
	said := captureStderr(t, func() { code, err = c.ForkMerge(append([]string{"perf", "--yes"}, options...)) })
	if code != 0 || err != nil {
		t.Fatalf("merge = (%d, %v): %s", code, err, said)
	}
	if forkspace.GitOut(repo, "rev-parse", "HEAD") != tip || gitDirty(repo) {
		t.Fatalf("the merge did not leave a clean project on the fork's commit: %s", forkspace.GitOut(repo, "status", "--porcelain"))
	}
	return said
}

// A merge writes only the files the project's sparse checkout selects, names the ones it left out, and
// the commits hold them all.
func TestMergeKeepsToTheProjectsSparseCheckout(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  []string
	}{
		{"cone", []string{"--cone", "app"}},
		{"patterns", []string{"--no-cone", "/*", "!/docs/"}},
		{"sparse index", []string{"--cone", "--sparse-index", "app"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, ws, c := sparseProject(t, tc.set...)
			said := mergePerf(t, c, repo, ws)
			if got := inFolder(repo); got != "app/main.txt" {
				t.Errorf("files in the folder = %q, want only app/main.txt", got)
			}
			if !strings.Contains(said, `"docs/guide.md" and "docs/new.md"`) {
				t.Errorf("the merge does not name the files it left out: %s", said)
			}
			if got := forkspace.GitOut(repo, "show", "HEAD:docs/new.md"); got != "from the fork" {
				t.Errorf("docs/new.md in the commit = %q", got)
			}
			// Git itself agrees with the folder and the index that the merge left.
			git(t, repo, "sparse-checkout", "reapply")
			if got := inFolder(repo); got != "app/main.txt" || gitDirty(repo) {
				t.Errorf("after Git's own reapply = %q, %q", got, forkspace.GitOut(repo, "status", "--porcelain"))
			}
		})
	}
}

// A linked worktree has a selection of its own, which the main checkout does not share.
func TestMergeUsesTheLinkedWorktreesOwnSparseCheckout(t *testing.T) {
	repo, ws, _ := sparseProject(t)
	linked := filepath.Join(filepath.Dir(repo), "linked")
	git(t, repo, "worktree", "add", "-q", "-b", "side", linked)
	git(t, linked, "sparse-checkout", "set", "--cone", "app")
	from, head := forkspace.GitOut(linked, "rev-parse", "HEAD"), forkspace.GitOut(ws, "rev-parse", "HEAD")
	if main, err := forkspace.ReadSparseCheckout(t.Context(), repo); err != nil || main.Active() {
		t.Fatalf("the main checkout's selection = %v, %v", main.Active(), err)
	}
	sparse, err := forkspace.ReadSparseCheckout(t.Context(), linked)
	if err != nil {
		t.Fatal(err)
	}
	git(t, linked, "fetch", "-q", ws, "refs/heads/perf:refs/heads/review/perf")
	if err := fastForward(linked, ws, "perf", from, head, sparse); err != nil {
		t.Fatal(err)
	}
	if got := inFolder(linked); got != "app/main.txt" {
		t.Errorf("files in the linked worktree = %q", got)
	}
}

// The fork's own sparse checkout, which its box writes, selects nothing in the project.
func TestMergeIgnoresTheForksSparseCheckout(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  []string
		want string
	}{
		{"a full project", nil, allFiles},
		{"a sparse project", []string{"--cone", "app"}, "app/main.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, ws, c := sparseProject(t, tc.set...)
			git(t, ws, "sparse-checkout", "set", "--cone", "docs")
			// Not the command: it lands the fork the same way and then keeps a fork that hides files.
			if landed, err := mergeOneForTest(t, c, repo, "", "perf", false); !landed || err != nil {
				t.Fatalf("merge = %v, %v", landed, err)
			}
			if got := inFolder(repo); got != tc.want {
				t.Errorf("files in the project = %q, want %q", got, tc.want)
			}
		})
	}
}

// Reviews and the merge policy read every changed file, also those that the project's or the fork's
// sparse checkout leaves out.
func TestReviewsCoverFilesOutsideTheSparseCheckout(t *testing.T) {
	repo, ws, c := sparseProject(t, "--cone", "app")
	writeTaskFile(t, filepath.Join(ws, "docs/key.txt"), "-----BEGIN OPENSSH PRIVATE KEY-----\nfixture\n")
	writeTaskFile(t, filepath.Join(ws, ".github/workflows/ship.yml"), "name: ship\n")
	git(t, ws, "add", "-A")
	git(t, ws, "commit", "-qm", "more")
	git(t, ws, "sparse-checkout", "set", "--cone", "app")

	var code int
	var err error
	var out string
	said := captureStderr(t, func() { out = captureStdout(t, func() { code, err = c.ForkReview([]string{"perf", "--stat"}) }) })
	if code != 0 || err != nil {
		t.Fatalf("review = (%d, %v)", code, err)
	}
	for _, want := range []string{"docs/guide.md", "docs/new.md", "docs/key.txt", ".github/workflows/ship.yml", "possible secret in docs/key.txt"} {
		if !strings.Contains(out, want) {
			t.Errorf("the review lacks %q: %s", want, out)
		}
	}
	if !strings.Contains(said, "Sparse checkout is on:") {
		t.Errorf("the review does not say that the project is sparse: %s", said)
	}

	// The copy that a gated review checks has all files.
	candidate, err := prepareForkReviewCandidate(c.cfg, repo, ws, "perf")
	if err != nil {
		t.Fatal(err)
	}
	defer candidate.cleanup()
	if got := inFolder(candidate.dir); got != allFiles || !pathExists(filepath.Join(candidate.dir, "docs/key.txt")) {
		t.Errorf("files in the review's copy = %q", got)
	}

	before := forkspace.GitOut(repo, "rev-parse", "HEAD")
	code, err = c.ForkMerge([]string{"perf", "--yes"})
	if text := requireBlock(t, code, err, 1).Error(); !strings.Contains(text, "docs/key.txt") {
		t.Errorf("the refusal does not name the secret outside the sparse checkout: %s", text)
	}
	if forkspace.GitOut(repo, "rev-parse", "HEAD") != before {
		t.Error("the refused merge moved the branch")
	}
}

// A selection that changed after the fork's review, or while the merge ran, refuses the merge. A new
// review accepts it.
func TestMergeRefusesASparseCheckoutChangedAfterTheReview(t *testing.T) {
	reviewAtTerminal(t, true)
	review := func(t *testing.T, c *Control, args ...string) {
		t.Helper()
		captureStderr(t, func() {
			captureStdout(t, func() {
				if code, err := c.ForkReview(append([]string{"perf"}, args...)); code != 0 || err != nil {
					t.Fatalf("review = (%d, %v)", code, err)
				}
			})
		})
	}
	refused := func(t *testing.T, c *Control, repo string) string {
		t.Helper()
		before := checkoutState(repo)
		code, err := c.ForkMerge([]string{"perf", "--yes"})
		text := requireBlock(t, code, err, 1).Error()
		if checkoutState(repo) != before {
			t.Error("the refused merge changed the project")
		}
		return text
	}

	for _, tc := range []struct {
		name     string
		set      []string
		change   func(t *testing.T, repo string)
		want     string
		listsNow bool
	}{
		{"turned on", nil, func(t *testing.T, repo string) { git(t, repo, "sparse-checkout", "set", "--cone", "app") }, "app/main.txt", true},
		{"other patterns", []string{"--cone", "app", "docs"}, func(t *testing.T, repo string) {
			writeTaskFile(t, filepath.Join(repo, ".git/info/sparse-checkout"), "/*\n!/*/\n/app/\n")
		}, "app/main.txt", true},
		{"turned off", []string{"--cone", "app"}, func(t *testing.T, repo string) { git(t, repo, "sparse-checkout", "disable") }, allFiles, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, ws, c := sparseProject(t, tc.set...)
			review(t, c)
			tc.change(t, repo)
			text := refused(t, c, repo)
			for _, want := range []string{"changed after fork perf was reviewed", "coop fork review perf"} {
				if !strings.Contains(text, want) {
					t.Errorf("the refusal lacks %q: %s", want, text)
				}
			}
			if strings.Contains(text, "git sparse-checkout list") != tc.listsNow {
				t.Errorf("git sparse-checkout list in the refusal, want %v: %s", tc.listsNow, text)
			}
			// A review for a program accepts no other selection by itself.
			review(t, c, "--json")
			refused(t, c, repo)
			// Nor does one that a script reads.
			reviewAtTerminal(t, false)
			review(t, c)
			refused(t, c, repo)
			reviewAtTerminal(t, true)
			review(t, c)
			mergePerf(t, c, repo, ws)
			if got := inFolder(repo); got != tc.want {
				t.Errorf("files in the folder = %q, want %q", got, tc.want)
			}
		})
	}

	t.Run("during the merge", func(t *testing.T) {
		repo, ws, _ := sparseProject(t, "--cone", "app")
		began, err := forkspace.ReadSparseCheckout(t.Context(), repo)
		if err != nil {
			t.Fatal(err)
		}
		git(t, repo, "fetch", "-q", ws, "refs/heads/perf:refs/heads/review/perf")
		git(t, repo, "sparse-checkout", "set", "--cone", "docs")
		before := checkoutState(repo)
		err = fastForward(repo, ws, "perf", forkspace.GitOut(repo, "rev-parse", "HEAD"), forkspace.GitOut(ws, "rev-parse", "HEAD"), began)
		if err == nil || !strings.Contains(err.Error(), "changed during the merge") || checkoutState(repo) != before {
			t.Fatalf("fast-forward = %v", err)
		}
	})
}

// A fork whose tasks were reviewed by a co:op that kept no selection needs one more review in a sparse
// project, and the loop's own record for a reviewed commit is not replaced when it runs again.
func TestReviewedTasksNeedARecordedSparseCheckout(t *testing.T) {
	repo, _, _, identity, c := prepareForkTaskCandidateHistory(t, "perf", false, func(t *testing.T, ws, id string) {
		writeTaskFile(t, filepath.Join(ws, "docs/new.md"), "from the fork\n")
		git(t, ws, "add", "-A")
		git(t, ws, "commit", "-qm", "change\n\nCoop-Task: "+id)
	}, nil)
	git(t, repo, "sparse-checkout", "set", "--no-cone", "/*", "!/docs/")

	landed, err := mergeOneForTest(t, c, repo, "", identity.Name, false)
	if landed || err == nil || !strings.Contains(err.Error(), "No sparse checkout is recorded") {
		t.Fatalf("merge without a record = %v, %v", landed, err)
	}
	RecordReviewedSparse(repo, identity)
	git(t, repo, "sparse-checkout", "add", "/docs/")
	RecordReviewedSparse(repo, identity)
	landed, err = mergeOneForTest(t, c, repo, "", identity.Name, false)
	if landed || err == nil || !strings.Contains(err.Error(), "changed after fork perf was reviewed") {
		t.Fatalf("merge after a change = %v, %v", landed, err)
	}
	git(t, repo, "sparse-checkout", "set", "--no-cone", "/*", "!/docs/")
	landed, err = mergeOneForTest(t, c, repo, "", identity.Name, false)
	if !landed || err != nil || pathExists(filepath.Join(repo, "docs/new.md")) {
		t.Fatalf("merge with the reviewed selection = %v, %v; docs/new.md in the folder: %v", landed, err, pathExists(filepath.Join(repo, "docs/new.md")))
	}
}

// Settings that co:op cannot take as data stop the merge, and never reach Git.
func TestMergeRefusesUnreadableSparseSettings(t *testing.T) {
	secret := filepath.Join(t.TempDir(), "secret")
	writeTaskFile(t, secret, "/app/\n")
	for _, tc := range []struct {
		name  string
		plant func(t *testing.T, patterns string)
	}{
		{"a link out of the project", func(t *testing.T, patterns string) {
			if err := os.Symlink(secret, patterns); err != nil {
				t.Fatal(err)
			}
		}},
		{"a folder", func(t *testing.T, patterns string) {
			if err := os.Mkdir(patterns, 0o755); err != nil {
				t.Fatal(err)
			}
		}},
		{"not text", func(t *testing.T, patterns string) { writeTaskFile(t, patterns, "/app/\x00\n") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, _, c := sparseProject(t, "--cone", "app")
			patterns := filepath.Join(repo, ".git/info/sparse-checkout")
			if err := os.Remove(patterns); err != nil {
				t.Fatal(err)
			}
			tc.plant(t, patterns)
			before := checkoutState(repo)
			code, err := c.ForkMerge([]string{"perf", "--yes"})
			if code == 0 || err == nil || !strings.Contains(err.Error(), "read the project's sparse checkout") || checkoutState(repo) != before {
				t.Fatalf("merge = (%d, %v)", code, err)
			}
		})
	}
}

// A selection that a box changed, together with a new commit in the fork, is not recorded by the loop or
// by a review for a program: the person accepts it in a review that shows it, or by its digest.
func TestOnlyAPersonAcceptsAnotherSparseCheckout(t *testing.T) {
	type sparseJSON struct {
		Sparse *struct {
			Active, Changed bool
			Digest          string
			LeftOut         []string `json:"left_out"`
			Count           int      `json:"left_out_count"`
		} `json:"sparse_checkout"`
	}
	read := func(t *testing.T, c *Control) (doc sparseJSON) {
		t.Helper()
		var code int
		var err error
		out := captureStdout(t, func() { captureStderr(t, func() { code, err = c.ForkReview([]string{"perf", "--json"}) }) })
		if code != 0 || err != nil {
			t.Fatalf("review --json = (%d, %v)", code, err)
		}
		if err := json.Unmarshal([]byte(out), &doc); err != nil {
			t.Fatal(err)
		}
		return doc
	}
	changed := func(t *testing.T) (repo, ws string, c *Control) {
		t.Helper()
		repo, ws, c = sparseProject(t)
		if doc := read(t, c); doc.Sparse != nil { // records the full checkout
			t.Fatalf("a full project's review has a sparse checkout: %+v", doc.Sparse)
		}
		git(t, repo, "sparse-checkout", "set", "--cone", "app")
		writeTaskFile(t, filepath.Join(ws, "app/more.txt"), "more\n")
		git(t, ws, "add", "-A")
		git(t, ws, "commit", "-qm", "more")
		identity, _, err := forkspace.ReadGeneration(repo, "perf")
		if err != nil {
			t.Fatal(err)
		}
		identity.Name = "perf"
		if said := captureStderr(t, func() { RecordReviewedSparse(repo, identity) }); !strings.Contains(said, "sparse checkout changed after fork perf was reviewed") {
			t.Errorf("the loop's record says nothing of the change: %s", said)
		}
		return repo, ws, c
	}
	refused := func(t *testing.T, repo string, c *Control, want string, args ...string) {
		t.Helper()
		before := checkoutState(repo)
		code, err := c.ForkMerge(append([]string{"perf", "--yes"}, args...))
		if text := requireBlock(t, code, err, 1).Error(); !strings.Contains(text, want) || checkoutState(repo) != before {
			t.Fatalf("merge %q: %s", args, text)
		}
	}
	left := []string{"docs/guide.md", "docs/new.md"}

	t.Run("in the review", func(t *testing.T) {
		reviewAtTerminal(t, true)
		repo, ws, c := changed(t)
		refused(t, repo, c, "changed after fork perf was reviewed")
		said := captureStderr(t, func() {
			captureStdout(t, func() {
				if code, err := c.ForkReview([]string{"perf", "--stat"}); code != 0 || err != nil {
					t.Fatalf("review = (%d, %v)", code, err)
				}
			})
		})
		for _, want := range []string{"changed after fork perf was reviewed", "keeps 2 changed files out of the project's folder", left[0], left[1]} {
			if !strings.Contains(said, want) {
				t.Errorf("the review lacks %q: %s", want, said)
			}
		}
		mergePerf(t, c, repo, ws)
	})

	t.Run("by its digest", func(t *testing.T) {
		repo, _, c := changed(t)
		doc := read(t, c)
		if doc.Sparse == nil || !doc.Sparse.Active || !doc.Sparse.Changed || !slices.Equal(doc.Sparse.LeftOut, left) || doc.Sparse.Count != 2 {
			t.Fatalf("sparse_checkout = %+v", doc.Sparse)
		}
		refused(t, repo, c, "changed after fork perf was reviewed")
		git(t, repo, "sparse-checkout", "set", "--cone", "docs")
		refused(t, repo, c, "changed after it was shown", "--sparse-checkout", doc.Sparse.Digest)
		git(t, repo, "sparse-checkout", "set", "--cone", "app")
		var code int
		var err error
		captureStderr(t, func() { code, err = c.ForkMerge([]string{"perf", "--yes", "--sparse-checkout", doc.Sparse.Digest}) })
		if code != 0 || err != nil || inFolder(repo) != "app/main.txt" {
			t.Fatalf("merge with the digest = (%d, %v); files %q", code, err, inFolder(repo))
		}
	})

	t.Run("turned off", func(t *testing.T) {
		repo, _, c := sparseProject(t, "--cone", "app")
		read(t, c)
		git(t, repo, "sparse-checkout", "disable")
		doc := read(t, c)
		if doc.Sparse == nil || doc.Sparse.Active || !doc.Sparse.Changed || doc.Sparse.LeftOut == nil {
			t.Fatalf("sparse_checkout = %+v", doc.Sparse)
		}
		var code int
		var err error
		captureStderr(t, func() { code, err = c.ForkMerge([]string{"perf", "--yes", "--sparse-checkout=" + doc.Sparse.Digest}) })
		if code != 0 || err != nil || inFolder(repo) != allFiles {
			t.Fatalf("merge with the digest = (%d, %v); files %q", code, err, inFolder(repo))
		}
	})

	t.Run("misused", func(t *testing.T) {
		_, _, c := sparseProject(t)
		for _, args := range [][]string{{"perf", "--sparse-checkout"}, {"perf", "--sparse-checkout="}, {"perf", "--sparse-checkout", "--yes"},
			{"--all", "--sparse-checkout", "x"}, {"perf", "--sparse-checkout", "x", "--sparse-checkout", "y"}} {
			if code, err := c.ForkMerge(args); code != 2 || err == nil {
				t.Errorf("merge %q = (%d, %v)", args, code, err)
			}
		}
	})
}

// Another merge in the project ends while this one is about to run: the patterns both use stay.
func TestSparseMergeKeepsItsPatternsWhileAnotherEnds(t *testing.T) {
	repo, ws, _ := sparseProject(t, "--cone", "app")
	sparse, err := forkspace.ReadSparseCheckout(t.Context(), repo)
	if err != nil {
		t.Fatal(err)
	}
	from, head := forkspace.GitOut(repo, "rev-parse", "HEAD"), forkspace.GitOut(ws, "rev-parse", "HEAD")
	git(t, repo, "fetch", "-q", ws, "refs/heads/perf:refs/heads/review/perf")
	merge, err := sparse.MergeCommand(t.Context(), repo, forkspace.CheckoutEnv(), "merge", "--ff-only", head)
	if err != nil {
		t.Fatal(err)
	}
	mine := filepath.Join(repo, "perf.txt")
	writeTaskFile(t, mine, "mine\n") // Git refuses to write over it
	if err := fastForward(repo, ws, "perf", from, head, sparse); err == nil {
		t.Fatal("the other merge replaced an untracked file")
	}
	if err := os.Remove(mine); err != nil {
		t.Fatal(err)
	}
	if out, err := merge.CombinedOutput(); err != nil {
		t.Fatalf("merge: %v: %s", err, out)
	}
	if got := inFolder(repo); got != "app/main.txt" {
		t.Errorf("files in the folder = %q", got)
	}
}

// With sparse checkout on, Git writes over a file it does not track where it refuses otherwise.
func TestSparseMergeKeepsFilesGitDoesNotTrack(t *testing.T) {
	for _, tc := range []struct{ name, file, change string }{
		{"an ignored file", "app/local.conf", "app/local.conf"},
		{"a file where a folder goes", "app/cache", "app/cache/a.txt"},
		{"a file in a folder where a file goes", "app/cache/a.txt", "app/cache"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, ws, c := sparseProject(t, "--cone", "app")
			writeTaskFile(t, filepath.Join(repo, ".git/info/exclude"), "local.conf\ncache\n")
			writeTaskFile(t, filepath.Join(ws, tc.change), "from the fork\n")
			git(t, ws, "add", "-f", tc.change)
			git(t, ws, "commit", "-qm", "more")
			mine := filepath.Join(repo, tc.file)
			writeTaskFile(t, mine, "mine\n")
			before := checkoutState(repo)
			var code int
			var err error
			said := captureStderr(t, func() { code, err = c.ForkMerge([]string{"perf", "--yes"}) })
			if err != nil {
				said += err.Error()
			}
			if code == 0 || !strings.Contains(said, tc.file) || !strings.Contains(said, "Git does not track") {
				t.Errorf("merge = (%d, %v): %s", code, err, said)
			}
			if got, _ := os.ReadFile(mine); string(got) != "mine\n" || checkoutState(repo) != before {
				t.Fatalf("the refused merge changed the project: %q", got)
			}
			if err := os.Remove(mine); err != nil {
				t.Fatal(err)
			}
			mergePerf(t, c, repo, ws)
		})
	}
	t.Run("a name in another case", func(t *testing.T) {
		repo, ws, c := sparseProject(t, "--cone", "app")
		writeTaskFile(t, filepath.Join(repo, ".git/info/exclude"), "/app/Local\n")
		writeTaskFile(t, filepath.Join(ws, "app/local/a.conf"), "from the fork\n")
		git(t, ws, "add", "-f", "app/local/a.conf")
		git(t, ws, "commit", "-qm", "more")
		mine := filepath.Join(repo, "app/Local/A.conf")
		writeTaskFile(t, mine, "mine\n")
		if !pathExists(filepath.Join(repo, "app/local/a.conf")) {
			t.Skip("names in another case are other files on this disk")
		}
		var code int
		var err error
		said := captureStderr(t, func() { code, err = c.ForkMerge([]string{"perf", "--yes"}) })
		if err != nil {
			said += err.Error()
		}
		if code == 0 || !strings.Contains(said, "app/Local/A.conf") || readLanded(t, mine) != "mine\n" {
			t.Fatalf("merge = (%d, %v): %s", code, err, said)
		}
	})
	t.Run("a tracked file that a folder replaces", func(t *testing.T) {
		repo, ws, c := sparseProject(t, "--cone", "app")
		git(t, ws, "rm", "-q", "app/main.txt")
		writeTaskFile(t, filepath.Join(ws, "app/main.txt/a.txt"), "from the fork\n")
		git(t, ws, "add", "-A")
		git(t, ws, "commit", "-qm", "more")
		mergePerf(t, c, repo, ws)
	})
}

// A Git LFS file outside the selection stays out of the folder and is no pointer to complain of; one
// inside gets its payload, which the project's store holds for both.
func TestSparseMergeBringsLFSPayloadsInsideTheSelection(t *testing.T) {
	for _, scope := range []string{"--global", "--local"} {
		t.Run(scope, func(t *testing.T) {
			repo, ws, c := sparseProject(t)
			writeTaskFile(t, filepath.Join(ws, ".gitattributes"), "*.bin filter=lfs diff=lfs merge=lfs -text\n")
			commitLFS(t, ws, "app/in.bin", "a picture inside")
			commitLFS(t, ws, "docs/out.bin", "a picture outside")
			installLFSFilterIn(t, repo, scope)
			git(t, repo, "sparse-checkout", "set", "--cone", "app")
			said := mergePerf(t, c, repo, ws, "--force") // .gitattributes counts as risky
			if strings.Contains(said, "pointer") || !strings.Contains(said, "docs/out.bin") {
				t.Errorf("the merge said: %s", said)
			}
			wantLFSFiles(t, repo, map[string]string{"app/in.bin": "a picture inside"})
			if pathExists(filepath.Join(repo, "docs/out.bin")) {
				t.Error("the merge wrote a file outside the sparse checkout")
			}
			_, object := lfsPointer("a picture outside")
			wantLFSFiles(t, repo, map[string]string{object: "a picture outside"})
		})
	}
}
