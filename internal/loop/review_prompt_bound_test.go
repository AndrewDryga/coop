package loop

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

// boxArgumentLimit is what a Linux box refuses as one program argument: 32 pages of 4096 bytes,
// counting the closing NUL. Measured with a real box: 131071 bytes start, 131072 do not.
const boxArgumentLimit = 131072

// A final review resumed on a long-lived queue covers every commit since its saved base, most of
// them other work. Its prompt goes to the box as one program argument, so it must stay under what
// a box accepts while it keeps what the review cannot do without: the subjects, their changes and
// gate warnings, the instructions and the response format.
func TestFinalReviewPromptOfALongRangeFitsOneProgramArgument(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	base := forkspace.GitOut(repo, "rev-parse", "HEAD")
	write := func(name, body string) {
		t.Helper()
		path := filepath.Join(repo, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Other sessions' work since the base: many tasks and far more files than one prompt can list.
	const otherTasks, filesPerTask = 60, 50
	for task := range otherTasks {
		for file := range filesPerTask {
			write(fmt.Sprintf("area%02d/component/generated_source_file_%04d.txt", task%12, task*filesPerTask+file), "line\n")
		}
		git("add", "-A")
		git("commit", "-qm", fmt.Sprintf("Other work number %d\n\nCoop-Task: other-task-%02d", task, task))
	}
	// The two tasks this review is about. One edits a gate file.
	write("internal/portal/handler.go", "package portal\n")
	git("add", "-A")
	git("commit", "-qm", "Add the portal handler\n\nCoop-Task: portal-handler")
	write("Makefile", "check:\n\ttrue\n")
	git("add", "-A")
	git("commit", "-qm", "Run the portal checks\n\nCoop-Task: portal-checks")
	head := forkspace.GitOut(repo, "rev-parse", "HEAD")

	cs, err := signoffChanges(repo, base, head, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(cs.stat) < boxArgumentLimit {
		t.Fatalf("the range's diffstat is %d bytes; the fixture must be larger than one program argument (%d) to mean anything", len(cs.stat), boxArgumentLimit)
	}
	subjects := []string{"portal-checks — " + filepath.Join(repo, ".agent/tasks/99_done/portal-checks"), "portal-handler — " + filepath.Join(repo, ".agent/tasks/99_done/portal-handler")}
	health := newLoopHealth()
	health.noteReopen([]string{"portal-handler"})

	stage := reviewStage{repo: repo, queues: []string{".agent/tasks"}, prompt: "Also run {loop.changes} past the portal checklist.", cs: cs, health: health, audits: newAuditEvidenceStore()}
	prompt, err := stage.build(subjects, reviewPart{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(prompt) > reviewPromptLimit || reviewPromptLimit >= boxArgumentLimit {
		t.Fatalf("the prompt is %d bytes: over its limit of %d, or the limit is not under what a box accepts (%d)", len(prompt), reviewPromptLimit, boxArgumentLimit)
	}
	for _, want := range []string{
		// The subjects, the instructions and the response format.
		"the ONLY tasks to review this pass:\n  - portal-checks — ", "  - portal-handler — ", "Do not modify task folders or source.",
		"AUDIT EVIDENCE — portal-checks — gate:", "AUDIT EVIDENCE — portal-handler — gate:", "REVIEW COMPLETE — PASS — reopened: none",
		// Their changes and what the run flagged about them.
		"- portal-handler — Add the portal handler\n    files: internal/portal/handler.go\n",
		"- portal-checks — Run the portal checks\n    files: Makefile\n",
		"portal-checks: edited gate file(s) Makefile — confirm the gate wasn't weakened to pass",
		"portal-handler: signoff reopened it 1×", "GATE INTEGRITY",
		// What was left out, and how the reviewer reads it.
		"Also in this range, not under review this pass:\n- other-task-00 — ",
		"more task(s) not listed. Read them with: git log --format='%h %s' " + base + ".." + head,
		"more file(s) not listed. Read them with: git diff --stat " + base + ".." + head,
		fmt.Sprintf("%d files changed", otherTasks*filesPerTask+2),
		"BEGIN UNTRUSTED EXACT COMMIT DIFF", "END UNTRUSTED EXACT COMMIT DIFF",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("the bounded prompt lost %q", want)
		}
	}
	// The diff shown is the subjects', not the first of the range.
	if diff := prompt[strings.Index(prompt, "BEGIN UNTRUSTED EXACT COMMIT DIFF"):]; !strings.Contains(diff, "Add the portal handler") {
		t.Errorf("the commit diff does not start with a subject's commit:\n%.400s", diff)
	}
	if at := strings.LastIndex(prompt, "FINAL RESPONSE FORMAT:"); at < strings.LastIndex(prompt, "END UNTRUSTED EXACT COMMIT DIFF") {
		t.Error("the response format is not the last part of the prompt")
	}
}

// A small run's review block is what it was: every task listed, the whole diffstat, no note about
// anything left out.
func TestReviewBlockOfASmallRunLeavesNothingOut(t *testing.T) {
	cs := loopChangeSet{
		tasks: []taskChanges{
			{id: "task-a", commits: []commitInfo{{"a1", "first"}}, files: []string{"a.go"}},
			{id: "task-b", commits: []commitInfo{{"b2", "second"}}, files: []string{"b.go"}},
		},
		stat: " a.go | 1 +\n b.go | 1 +\n 2 files changed, 2 insertions(+)",
		rng:  "base..head",
	}
	for name, subjects := range map[string][]string{"every task under review": nil, "one task under review": {"task-b"}} {
		block := cs.reviewBlock(newLoopHealth(), subjects)
		for _, want := range []string{"- task-a — first\n    files: a.go\n", "- task-b — second\n    files: b.go\n", cs.stat} {
			if !strings.Contains(block, want) {
				t.Errorf("%s: the block lost %q:\n%s", name, want, block)
			}
		}
		if strings.Contains(block, "not listed") {
			t.Errorf("%s: a small block says it left something out:\n%s", name, block)
		}
	}
	// With one subject, the other task is set apart, after it.
	block := cs.reviewBlock(newLoopHealth(), []string{"task-b"})
	if b, others, a := strings.Index(block, "- task-b"), strings.Index(block, "Also in this range, not under review this pass:"), strings.Index(block, "- task-a"); !(b < others && others < a) {
		t.Errorf("the subject does not come first, with the rest set apart:\n%s", block)
	}
}

// What a box wrote into a commit subject or a path cannot grow the block: one field is cut, and the
// tasks that are not under review stop at their budget. A subject's entry is never dropped.
func TestReviewBlockBoundsWhatABoxWrote(t *testing.T) {
	long := strings.Repeat("x", 50_000)
	cs := loopChangeSet{rng: "base..head"}
	for i := range 300 {
		cs.tasks = append(cs.tasks, taskChanges{id: fmt.Sprintf("task-%03d", i), commits: []commitInfo{{"c0", long}}, files: []string{long + ".go"}})
	}
	block := cs.reviewBlock(newLoopHealth(), []string{"task-299"})
	if len(block) > reviewOtherTasksBudget+4<<10 {
		t.Fatalf("the block is %d bytes with one subject and %d bytes for the other tasks", len(block), reviewOtherTasksBudget)
	}
	if !strings.Contains(block, "- task-299 — ") || !strings.Contains(block, "more task(s) not listed") {
		t.Fatalf("the subject's entry or the note about the rest is missing:\n%.600s", block)
	}
}

// A task that is not listed can still have edited a gate file. Its entry goes, its warning does not:
// one line names the gate files such tasks edited.
func TestReviewBlockNamesGateFilesOfTasksItDoesNotList(t *testing.T) {
	filler := strings.Repeat("y", 150)
	cs := loopChangeSet{rng: "base..head"}
	for i := range 200 {
		cs.tasks = append(cs.tasks, taskChanges{id: fmt.Sprintf("task-%03d", i), commits: []commitInfo{{"c0", filler}}, files: []string{filler + ".go"}})
	}
	cs.tasks = append(cs.tasks,
		// Larger than the room the listed entries leave, so it cannot slip in behind them.
		taskChanges{id: "unknown-to-the-queue", commits: []commitInfo{{"c1", filler}}, files: []string{"Makefile", filler + "1.go", filler + "2.go"}},
		taskChanges{id: "task-under-review", commits: []commitInfo{{"c2", "the reviewed change"}}, files: []string{"app.go"}})
	block := cs.reviewBlock(newLoopHealth(), []string{"task-under-review"})
	if strings.Contains(block, "unknown-to-the-queue") {
		t.Fatal("the fixture is too small: the task that edits the gate file is still listed")
	}
	if want := "tasks not listed above: edited gate file(s) Makefile — confirm the gate wasn't weakened to pass"; !strings.Contains(block, want) {
		t.Fatalf("the block lost the gate warning of a task it does not list; want %q in:\n%.800s", want, block[max(0, len(block)-800):])
	}
}

// A diffstat whose file lines fit says nothing was left out, even when its totals line is cut.
func TestBoundedStatOnlyCountsFilesItLeftOut(t *testing.T) {
	stat := " a.go | 1 +\n b.go | 1 +\n " + strings.Repeat("9", reviewStatBudget) + " files changed"
	got := boundedStat(stat, "base..head")
	if strings.Contains(got, "not listed") || !strings.HasPrefix(got, " a.go | 1 +\n b.go | 1 +\n") || len(got) > reviewStatBudget {
		t.Fatalf("a diffstat with every file listed = %d bytes:\n%.200s", len(got), got)
	}
	if got := boundedStat(" a.go | 1 +\n 1 file changed", "base..head"); got != " a.go | 1 +\n 1 file changed" {
		t.Fatalf("a small diffstat changed: %q", got)
	}
}

// The diff is cut to fit, so its order decides what the reviewer sees: the subjects' commits, then
// commits bound to no task (a reopened subject's rework is one), then everything else.
func TestReviewPatchShowsSubjectsThenUnboundCommitsFirst(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	commit := func(subject string) string {
		t.Helper()
		git("commit", "-q", "--allow-empty", "-m", subject)
		return forkspace.GitOut(repo, "rev-parse", "--short", "HEAD")
	}
	other, subject, rework := commit("other task's change"), commit("subject's change"), commit("rework after review")
	cs := loopChangeSet{
		tasks: []taskChanges{{id: "other", commits: []commitInfo{{sha: other}}}, {id: "subject", commits: []commitInfo{{sha: subject}}}},
		misc:  []commitInfo{{sha: rework}},
	}
	patch := reviewPatch(repo, cs, []string{"subject"})
	first, second, third := strings.Index(patch, "subject's change"), strings.Index(patch, "rework after review"), strings.Index(patch, "other task's change")
	if first < 0 || !(first < second && second < third) {
		t.Fatalf("commit order in the diff (subject %d, rework %d, other %d):\n%s", first, second, third, patch)
	}
}

func TestSeedReviewPromptLeavesOutWholeOptionalBlocksUntilItFits(t *testing.T) {
	const base = "Review these tasks.\n\nFINAL RESPONSE FORMAT: one line."
	changes := reviewContext{text: "\n\n## What this loop changed\n- task-a\n"}
	big := strings.Repeat("é", reviewPromptLimit/2) // two bytes each: as long as the limit, in half as many characters
	evidence := reviewContext{text: "\n\n## Evidence\n", standIn: auditEvidenceStandIn}
	packet := reviewContext{text: "\n\n## Packet\nBEGIN\n" + big + "\nEND\n", standIn: reviewPacketStandIn}

	small, err := seedReviewPrompt(base, evidence, changes, reviewContext{text: "\n\n## Packet\n", standIn: reviewPacketStandIn})
	if err != nil || small != "Review these tasks.\n\n\n\n## Evidence\n\n\n## What this loop changed\n- task-a\n\n\n## Packet\n\n\nFINAL RESPONSE FORMAT: one line." {
		t.Fatalf("a prompt that fits = %q, %v; want every block, in order, before the format", small, err)
	}

	got, err := seedReviewPrompt(base, evidence, changes, packet)
	if err != nil || len(got) > reviewPromptLimit {
		t.Fatalf("a prompt with a packet too large = %d bytes, %v", len(got), err)
	}
	for _, want := range []string{"## Evidence", "## What this loop changed", reviewPacketStandIn, "FINAL RESPONSE FORMAT: one line."} {
		if !strings.Contains(got, want) {
			t.Errorf("after leaving the packet out, the prompt lost %q", want)
		}
	}
	if strings.Contains(got, "BEGIN") || strings.Contains(got, "END") {
		t.Error("the packet was cut, not left out: one of its markers remains")
	}

	// The last optional block goes first; the next only if that was not enough.
	bigEvidence := reviewContext{text: "\n\n## Evidence\n" + big, standIn: auditEvidenceStandIn}
	got, err = seedReviewPrompt(base, bigEvidence, changes, packet)
	if err != nil || !strings.Contains(got, auditEvidenceStandIn) || !strings.Contains(got, reviewPacketStandIn) || !strings.Contains(got, "## What this loop changed") {
		t.Fatalf("with both optional blocks too large: %d bytes, %v", len(got), err)
	}

	// The host's own response format is the last one: text a project prompt quoted does not move it.
	quoted, err := seedReviewPrompt("Quote: FINAL RESPONSE FORMAT: none.\n\nFINAL RESPONSE FORMAT: one line.", changes)
	if err != nil || quoted != "Quote: FINAL RESPONSE FORMAT: none.\n\n"+changes.text+"\n\nFINAL RESPONSE FORMAT: one line." {
		t.Fatalf("with the marker quoted earlier = %q, %v", quoted, err)
	}

	// What the review cannot do without is never left out: no reviewer starts on less.
	if got, err := seedReviewPrompt(base, evidence, reviewContext{text: big + big}, packet); err == nil || got != "" || !strings.Contains(err.Error(), "one program argument") {
		t.Fatalf("a change block too large on its own = %d bytes, %v; want an error and no prompt", len(got), err)
	}
	if got, err := seedReviewPrompt(big+big+base, changes); err == nil || got != "" {
		t.Fatalf("instructions too large on their own = %d bytes, %v; want an error and no prompt", len(got), err)
	}
}

func TestSeedReviewPromptKeepsRequiredTaggedRepairWhenPacketIsDropped(t *testing.T) {
	cs := loopChangeSet{tasks: []taskChanges{{
		id: "task-a", acceptedRepair: [2]string{
			"0123456789abcdef0123456789abcdef01234567",
			"89abcdef0123456789abcdef0123456789abcdef",
		},
	}}}
	required := reviewContext{text: cs.acceptedRepairBlock([]string{"task-a"})}
	packetBody := strings.Repeat("optional packet ", reviewPromptLimit/len("optional packet ")+1)
	packet := reviewContext{text: "\n\nBEGIN PACKET\n" + packetBody + "\nEND PACKET\n", standIn: reviewPacketStandIn}
	base := "Review the task.\n\nFINAL RESPONSE FORMAT: one line."

	got, err := seedReviewPrompt(base, required, packet)
	if err != nil || len(got) > reviewPromptLimit {
		t.Fatalf("prompt after dropping optional packet = %d bytes, %v", len(got), err)
	}
	for _, want := range []string{
		"Host-approved tagged-repair context", "task-a",
		"0123456789abcdef0123456789abcdef01234567",
		"89abcdef0123456789abcdef0123456789abcdef",
		reviewPacketStandIn, "FINAL RESPONSE FORMAT: one line.",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("bounded prompt lost required context %q:\n%s", want, got)
		}
	}
	if got, err := seedReviewPrompt(strings.Repeat("x", reviewPromptLimit)+base, required, packet); err == nil || got != "" {
		t.Fatal("oversized required context did not refuse the prompt")
	}
	if strings.Contains(got, "BEGIN PACKET") || strings.Contains(got, "optional packet") || strings.Contains(got, "END PACKET") {
		t.Error("optional packet was not dropped as a whole")
	}
}

// The packet's budget is in bytes, like the limit it serves: a diff in a script of two bytes a
// character, each one column wide, must not double it, and the cut must not split a character or
// lose the END marker.
func TestReviewPacketBudgetCountsBytes(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	if err := os.WriteFile(filepath.Join(repo, "notes.txt"), []byte(strings.Repeat("изменённая строка текста\n", 3000)), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "notes.txt")
	git("commit", "-qm", "добавить заметки")
	sha := forkspace.GitOut(repo, "rev-parse", "--short", "HEAD")
	packet := reviewPacket(repo, nil, nil, loopChangeSet{tasks: []taskChanges{{
		id: "task-a", commits: []commitInfo{{sha: sha, subject: "добавить заметки"}}, files: []string{"notes.txt"},
	}}})
	if len(packet) > reviewPacketBudget || !utf8.ValidString(packet) || !strings.HasSuffix(packet, "\nEND UNTRUSTED EXACT COMMIT DIFF\n") {
		t.Fatalf("a packet of two-byte characters: %d bytes (budget %d), valid text %v, closed %v",
			len(packet), reviewPacketBudget, utf8.ValidString(packet), strings.HasSuffix(packet, "\nEND UNTRUSTED EXACT COMMIT DIFF\n"))
	}
	if !strings.Contains(packet, "изменённая строка текста") {
		t.Fatalf("the packet holds none of the diff:\n%.400s", packet)
	}
}

func TestTruncateBytesNeverSplitsACharacter(t *testing.T) {
	for _, test := range []struct {
		in   string
		n    int
		want string
	}{
		{"short", 10, "short"}, {"exact", 5, "exact"}, {"toolong", 6, "too…"}, {"ééééé", 7, "éé…"}, {"ééééé", 6, "é…"},
		{"漢字漢字", 8, "漢…"}, {"abc", 2, ""}, {"abc", 0, ""}, {"", 4, ""},
	} {
		got := truncateBytes(test.in, test.n)
		if got != test.want || len(got) > test.n || !utf8.ValidString(got) {
			t.Errorf("truncateBytes(%q, %d) = %q (%d bytes), want %q", test.in, test.n, got, len(got), test.want)
		}
	}
}
