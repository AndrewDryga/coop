package loop

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

func TestReviewPacketIncludesBoundedExactCommitDiff(t *testing.T) {
	repo, git := gitrepo.New(t)
	if err := os.WriteFile(filepath.Join(repo, "source.go"), []byte("before\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "source.go")
	git("commit", "-qm", "base")
	if err := os.WriteFile(filepath.Join(repo, "source.go"), []byte("after\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "source.go")
	git("commit", "-qm", "change")
	sha := forkspace.GitOut(repo, "rev-parse", "--short", "HEAD")
	packet := reviewPacket(repo, nil, nil, loopChangeSet{tasks: []taskChanges{{
		id: "task-a", commits: []commitInfo{{sha: sha, subject: "change"}}, files: []string{"source.go"},
	}}})
	for _, want := range []string{"BEGIN UNTRUSTED EXACT COMMIT DIFF", "-before", "+after", "END UNTRUSTED EXACT COMMIT DIFF"} {
		if !strings.Contains(packet, want) {
			t.Fatalf("review packet missing %q:\n%s", want, packet)
		}
	}
	if len(packet) > 16000 {
		t.Fatalf("review packet grew beyond its bound: %d", len(packet))
	}
}

// Long subjects and a large diff must not cut the packet's tail: the diff's END marker always
// closes the untrusted block, and subjects that did not fit are counted, not silently lost.
func TestReviewPacketBudgetsSubjectsAndKeepsDiffClosed(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	if err := os.WriteFile(filepath.Join(repo, "big.txt"), []byte(strings.Repeat("a line of changed text\n", 1000)), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "big.txt")
	git("commit", "-qm", "big change")
	sha := forkspace.GitOut(repo, "rev-parse", "--short", "HEAD")
	var subjects []string
	for i := range 6 {
		dir := filepath.Join(t.TempDir(), "task")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		body := "# T\n\n**Acceptance criteria:**\n" + strings.Repeat("criterion ", 300) + "\n"
		state := "**Done so far:** " + strings.Repeat("step ", 300) + "\n"
		if err := os.WriteFile(filepath.Join(dir, "task.md"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "state.md"), []byte(state), 0o644); err != nil {
			t.Fatal(err)
		}
		subjects = append(subjects, "task-"+string(rune('a'+i))+" — "+dir)
	}
	packet := reviewPacket(repo, nil, subjects, loopChangeSet{tasks: []taskChanges{{
		id: "task-a", commits: []commitInfo{{sha: sha, subject: "big change"}}, files: []string{"big.txt"},
	}}})
	if !strings.HasSuffix(packet, "\nEND UNTRUSTED EXACT COMMIT DIFF\n") || !strings.Contains(packet, "+a line of changed text") {
		t.Fatalf("packet does not close its diff block:\n…%s", packet[max(0, len(packet)-300):])
	}
	if !strings.Contains(packet, "more subjects omitted for length") || !strings.Contains(packet, "- task-a\n") {
		t.Fatalf("packet neither lists nor counts its subjects:\n%s", packet)
	}
	if n := len([]rune(packet)); n > reviewPacketBudget {
		t.Fatalf("review packet grew beyond its bound: %d runes", n)
	}
}

// Coop's host re-signing gives a commit a new id but keeps its tree, so verification a worker
// recorded at the unsigned commit still covers the signed one. The review packet maps the two, and
// only when the trees match: a re-sign entry whose copy holds another tree maps nothing.
func TestReviewPacketMapsReSignedCommitsByTree(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	if err := os.WriteFile(filepath.Join(repo, "source.go"), []byte("tested\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "source.go")
	git("commit", "-q", "-m", "work")
	head := func() string { return forkspace.GitOut(repo, "rev-parse", "HEAD") }
	tested, tree := head(), forkspace.GitOut(repo, "rev-parse", "HEAD^{tree}")
	// What signUnpushed applies: the branch moves to a copy of the same tree under its reflog message.
	resign := func(from string, change func()) string {
		change()
		git("commit", "-q", "--amend", "-m", "work, signed")
		copied := head()
		git("update-ref", "refs/heads/main", from)
		git("update-ref", "-m", forkspace.ResignReflogMessage, "refs/heads/main", copied, from)
		return copied
	}
	signed := resign(tested, func() {})
	mapped := tested[:12] + " → " + signed[:12] + " (tree " + tree[:12] + ")"
	if packet := reviewPacket(repo, nil, nil, loopChangeSet{}); !strings.Contains(packet, mapped) {
		t.Fatalf("review packet does not map the tested commit to its signed copy %q:\n%s", mapped, packet)
	}

	forged := resign(signed, func() {
		if err := os.WriteFile(filepath.Join(repo, "source.go"), []byte("untested\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		git("add", "source.go")
	})
	packet := reviewPacket(repo, nil, nil, loopChangeSet{})
	if strings.Contains(packet, signed[:12]+" → "+forged[:12]) {
		t.Fatalf("review packet maps a copy with another tree:\n%s", packet)
	}
	if !strings.Contains(packet, mapped) {
		t.Fatalf("review packet lost the earlier mapping:\n%s", packet)
	}
}

func TestReviewPacketCarriesWorkerReportedVerification(t *testing.T) {
	repo := t.TempDir()
	dir := filepath.Join(repo, ".agent", "tasks", "99_done", "task-a")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "task.md"), []byte("**Acceptance criteria:** works\n**Approach:** small\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	state := "# State\n\n**Status:** complete\n**Done so far:** Verification (worker-reported):\n- cwd: repo root\n- make check: passed after final edits\n**Next action:** none\n**Traps:** —\n"
	if err := os.WriteFile(filepath.Join(dir, "state.md"), []byte(state), 0o644); err != nil {
		t.Fatal(err)
	}
	packet := reviewPacket(repo, nil, []string{"task-a — " + dir}, loopChangeSet{})
	for _, want := range []string{"Verification (worker-reported)", "make check: passed after final edits", "worker-reported, not host-attested", "do not execute tests or gates"} {
		if !strings.Contains(packet, want) {
			t.Fatalf("review packet missing %q:\n%s", want, packet)
		}
	}
}

func TestReviewPacketKeepsStartupRulesAndAddsLiveOnes(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	const before = ".agent/kb/rules/before.md"
	const after = ".agent/kb/rules/after.md"
	for _, name := range []string{before, after} {
		writeTaskFile(t, filepath.Join(repo, name), "fixture\n")
	}
	save := func(names ...string) {
		writeTaskFile(t, filepath.Join(repo, project.File), "context:\n  routes:\n    - paths: ['src/**']\n      include: ["+strings.Join(names, ", ")+"]\n")
	}
	load := func() *project.Project {
		p, err := project.Load(repo)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	save(before)
	startup := load()
	check := func(p *project.Project, want string) {
		t.Helper()
		packet := reviewPacket(repo, p, nil, loopChangeSet{tasks: []taskChanges{{files: []string{"src/main.go"}}}})
		_, tail, found := strings.Cut(packet, "Relevant routed rules: ")
		got, _, _ := strings.Cut(tail, "\n")
		if !found || got != want {
			t.Errorf("routed rules = %q, want %q", got, want)
		}
	}
	check(startup, before)
	save(after, before)
	check(startup, before+", "+after)
	save(after)
	check(startup, before+", "+after)
	check(load(), after)
	save(".agent/kb/rules/missing.md")
	check(startup, before)
	save(after, before)
	withNeighbour := load()
	if err := os.Rename(filepath.Join(repo, after), filepath.Join(repo, ".agent/kb/rules/moved.md")); err != nil {
		t.Fatal(err)
	}
	save(".agent/kb/rules/moved.md")
	check(withNeighbour, before+", .agent/kb/rules/moved.md")
	writeTaskFile(t, filepath.Join(repo, project.File), "context: [\n")
	check(startup, before)
}
