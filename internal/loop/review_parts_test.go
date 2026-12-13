package loop

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

// A round that fits one prompt is one part, and its prompt is the one a round built before rounds
// ran in parts: the same blocks, in the same order, through the same bound. Verification too.
func TestReviewPartsOfAStageThatFitsKeepItsPrompt(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	base := forkspace.GitOut(repo, "rev-parse", "HEAD")
	for _, id := range []string{"task-a", "task-b"} {
		if err := os.WriteFile(filepath.Join(repo, id+".go"), []byte("package app\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		git("add", "-A")
		git("commit", "-qm", "Change "+id+"\n\nCoop-Task: "+id)
	}
	cs, err := signoffChanges(repo, base, forkspace.GitOut(repo, "rev-parse", "HEAD"), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	queues := []string{".agent/tasks"}
	subjectIDs := []string{"task-a", "task-b"}
	subjects := []string{"task-a — " + filepath.Join(repo, ".agent/tasks/99_done/task-a"), "task-b — " + filepath.Join(repo, ".agent/tasks/99_done/task-b")}
	health := newLoopHealth()
	health.noteReopen([]string{"task-b"})
	audits := newAuditEvidenceStore()
	audits.put("task-a", auditEvidence{verdict: "PASS", gate: "make check — exit 0", findings: "none"})
	const appendPrompt, verifyPrompt = "Also check {loop.tasks} against the release notes.", "Run the e2e checks of {loop.affected}."
	// The loop's placement: the first part of a stage in one part is the zero part.
	place := func(index, count int) reviewPart {
		if count == 1 {
			return reviewPart{}
		}
		return reviewPart{index: index, count: count, total: len(subjects)}
	}

	review := reviewStage{repo: repo, queues: queues, prompt: appendPrompt, cs: cs, health: health, audits: audits}
	parts, err := review.split(subjects, 0, place)
	if err != nil || len(parts) != 1 || !slices.Equal(parts[0], subjects) {
		t.Fatalf("parts of a round that fits = %v, %v; want one part with every subject", parts, err)
	}
	got, err := review.build(subjects, place(1, 1), nil)
	want, wantErr := seedReviewPrompt(
		loopSignoffPrompt(repo, queues, substituteLoopVars(appendPrompt, cs, health, subjectIDs), subjects),
		reviewContext{text: audits.signoffBlock(subjectIDs), standIn: auditEvidenceStandIn},
		reviewContext{text: cs.acceptedRepairBlock(subjectIDs)},
		reviewContext{text: cs.reviewBlock(health, subjectIDs)},
		reviewContext{text: reviewPacket(repo, nil, subjects, cs), standIn: reviewPacketStandIn},
	)
	if err != nil || wantErr != nil || got != want {
		t.Fatalf("one-part review prompt changed (%v, %v):\ngot:\n%s\nwant:\n%s", err, wantErr, got, want)
	}

	verify := reviewStage{repo: repo, queues: queues, prompt: verifyPrompt, verify: true, cs: cs, health: health}
	parts, err = verify.split(subjectIDs, 0, place)
	if err != nil || len(parts) != 1 || !slices.Equal(parts[0], subjectIDs) {
		t.Fatalf("parts of a verification that fits = %v, %v; want one part with every subject", parts, err)
	}
	got, err = verify.build(subjectIDs, place(1, 1), nil)
	want, wantErr = seedReviewPrompt(
		substituteLoopVars(verifyPrompt, cs, health, subjectIDs)+"\n\n"+auditEvidencePrompt(subjectIDs)+"\n\n"+reviewContextFooter(repo, queues),
		reviewContext{text: cs.acceptedRepairBlock(subjectIDs)},
		reviewContext{text: cs.reviewBlock(health, subjectIDs)},
		reviewContext{text: reviewPacket(repo, nil, nil, cs), standIn: reviewPacketStandIn},
	)
	if err != nil || wantErr != nil || got != want {
		t.Fatalf("one-part verification prompt changed (%v, %v):\ngot:\n%s\nwant:\n%s", err, wantErr, got, want)
	}
	// The changes bound to no task: one part with no subject.
	got, err = verify.build(nil, place(1, 1), nil)
	want, wantErr = seedReviewPrompt(
		substituteLoopVars(verifyPrompt, cs, health, nil)+"\n\n"+auditEvidencePrompt(nil)+"\n\n"+reviewContextFooter(repo, queues),
		reviewContext{text: cs.acceptedRepairBlock(nil)},
		reviewContext{text: cs.reviewBlock(health, nil)},
		reviewContext{text: reviewPacket(repo, nil, nil, cs), standIn: reviewPacketStandIn},
	)
	if err != nil || wantErr != nil || got != want {
		t.Fatalf("unbound verification prompt changed (%v, %v):\ngot:\n%s\nwant:\n%s", err, wantErr, got, want)
	}
}

// A round too large for one prompt splits into the fewest parts that fit, of consecutive subjects,
// sizes differing by at most one, and every part builds a prompt that fits. The fixture is the
// measured shape: 300 subjects with 55-character IDs and four files each.
func TestReviewPartsSplitARoundTooLargeForOnePrompt(t *testing.T) {
	repo := t.TempDir()
	cs := loopChangeSet{rng: "base..head"}
	var subjects []string
	for i := range 300 {
		id := fmt.Sprintf("2026-11-%03d-%s", i, strings.Repeat("x", 44))
		var files []string
		for j := range 4 {
			files = append(files, fmt.Sprintf("internal/component%03d/subsystem/file_with_a_long_name_%d.go", i, j))
		}
		cs.tasks = append(cs.tasks, taskChanges{id: id, commits: []commitInfo{{sha: fmt.Sprintf("%07d", i), subject: "Change the component behind " + id}}, files: files})
		subjects = append(subjects, id+" — "+filepath.Join(repo, ".agent/tasks/99_done", id))
	}
	stage := reviewStage{repo: repo, queues: []string{".agent/tasks"}, cs: cs, health: newLoopHealth(), audits: newAuditEvidenceStore()}
	floors := map[int][]int{} // part count → each part's floor
	parts, failed, _ := reviewParts(subjects, reviewPromptLimit, func(p []string, index, count int) int {
		size := stage.floor(p, reviewPart{index: index, count: count, total: len(subjects)})
		floors[count] = append(floors[count], size)
		return size
	})
	if failed != nil || len(parts) < 2 {
		t.Fatalf("parts of 300 subjects = %d, %v; want more than one", len(parts), failed)
	}
	if got := slices.Concat(parts...); !slices.Equal(got, subjects) {
		t.Fatal("the parts are not the subjects in their order, each once")
	}
	sizes := make([]int, len(parts))
	for i, part := range parts {
		sizes[i] = len(part)
	}
	if slices.Max(sizes)-slices.Min(sizes) > 1 {
		t.Fatalf("part sizes %v differ by more than one", sizes)
	}
	for i, part := range parts {
		prompt, err := stage.build(part, reviewPart{index: i + 1, count: len(parts), total: len(subjects)}, nil)
		if err != nil || len(prompt) > reviewPromptLimit {
			t.Fatalf("part %d of %d builds %d bytes, %v; want at most %d", i+1, len(parts), len(prompt), err, reviewPromptLimit)
		}
	}
	if !slices.ContainsFunc(floors[len(parts)-1], func(size int) bool { return size > reviewPromptLimit }) {
		t.Fatalf("%d parts would fit too: %v", len(parts)-1, floors[len(parts)-1])
	}
	t.Logf("300 subjects: %d parts of %d; floors by count: %v", len(parts), len(parts[0]), floors)
}

// A part of one task that does not fit ends the split at once: more parts cannot make it shorter.
func TestReviewPartsStopAtAPartOfOneTaskThatDoesNotFit(t *testing.T) {
	subjects := []string{"task-a", "task-b", "task-c", "task-d"}
	counts := 0
	parts, failed, size := reviewParts(subjects, 1000, func(p []string, index, count int) int {
		counts = max(counts, count)
		if slices.Contains(p, "task-c") {
			return 2000
		}
		return 100 * len(p)
	})
	if parts != nil || !slices.Equal(failed, []string{"task-c"}) || size != 2000 || counts != 3 {
		t.Fatalf("split = %v, part %v of %d bytes after %d counts; want task-c alone, 2000 bytes, after 3", parts, failed, size, counts)
	}
}

// When the instructions every part repeats do not fit by themselves, no split helps, and the stage
// says so before it measures a part. The size it gives for signoff.prompt is the one after
// {loop.tasks} is filled in, which names every task of the range in every part.
func TestReviewPartsRefuseInstructionsTooLargeForAnyPart(t *testing.T) {
	repo := t.TempDir()
	cs := loopChangeSet{rng: "base..head"}
	var subjects []string
	for i := range 3000 {
		id := fmt.Sprintf("2026-11-%04d-%s", i, strings.Repeat("y", 40))
		cs.tasks = append(cs.tasks, taskChanges{id: id})
		subjects = append(subjects, id+" — "+id)
	}
	const prompt = "Check {loop.tasks} against the release notes."
	stage := reviewStage{repo: repo, queues: []string{".agent/tasks"}, prompt: prompt, cs: cs, health: newLoopHealth(), audits: newAuditEvidenceStore()}
	measured := 0
	parts, err := stage.split(subjects, 0, func(index, count int) reviewPart {
		measured++
		return reviewPart{index: index, count: count, total: len(subjects)}
	})
	var tooLong reviewPromptTooLong
	if parts != nil || !errors.As(err, &tooLong) || tooLong.task != "" || measured != 0 {
		t.Fatalf("split = %v, %v after %d part measures; want the instructions refused before any part", parts, err, measured)
	}
	filled := len(substituteLoopVars(prompt, cs, newLoopHealth(), nil))
	if tooLong.own != filled || filled < reviewPromptLimit {
		t.Fatalf("signoff.prompt's share = %d bytes, want %d: the prompt with {loop.tasks} filled in", tooLong.own, filled)
	}
	want := fmt.Sprintf("The review instructions alone are %d KB, and a box takes at most 120 KB as one program argument.\nsignoff.prompt is %d KB of them with its {loop.*} variables filled in.", kb(tooLong.size), kb(filled))
	if got := tooLong.detail(); got != want {
		t.Fatalf("detail:\n%s\nwant:\n%s", got, want)
	}

	// A verification of the changes bound to no task has one part with no task: the instructions.
	verify := reviewStage{repo: repo, queues: []string{".agent/tasks"}, prompt: strings.Repeat("Run every check. ", reviewPromptLimit/16), verify: true, cs: cs, health: newLoopHealth()}
	parts, err = verify.split(nil, 0, func(index, count int) reviewPart { return reviewPart{} })
	if parts != nil || !errors.As(err, &tooLong) || tooLong.task != "" || tooLong.setting != "verify.prompt" ||
		!strings.HasPrefix(tooLong.detail(), "The review instructions alone are ") || !strings.HasSuffix(tooLong.detail(), fmt.Sprintf("\nverify.prompt is %d KB of them.", kb(len(verify.prompt)))) {
		t.Fatalf("an unbound verification too large = %v, %v: %s", parts, err, tooLong.detail())
	}
}

// A size over the limit is rounded up, so it never reads as the limit, and the part of one task that
// does not fit is named with the project prompt's share of it.
func TestReviewPromptTooLongNamesWhatDoesNotFit(t *testing.T) {
	for _, test := range []struct {
		err  reviewPromptTooLong
		want string
	}{
		{reviewPromptTooLong{task: "task-b", setting: "verify.prompt", size: reviewPromptLimit + 1, own: 3000},
			"The review prompt for task task-b alone is 121 KB without its optional context, and a box takes at most 120 KB as one program argument.\nverify.prompt is 3 KB of it."},
		{reviewPromptTooLong{task: "task-b", setting: "signoff.prompt", size: reviewPromptLimit + 1},
			"The review prompt for task task-b alone is 121 KB without its optional context, and a box takes at most 120 KB as one program argument."},
	} {
		if got := test.err.detail(); got != test.want {
			t.Errorf("detail:\n%s\nwant:\n%s", got, test.want)
		}
	}
}

// The pending review keeps the prompt of the run that started it, so running the loop again fails
// the same way: the failure names the one command that gives it the prompt in .agent/loop.yaml. A
// fork loop has no such command, and a shorter project prompt cannot help a stage that has none or
// whose rest does not fit without it.
func TestReviewPromptTooLongFailure(t *testing.T) {
	const reread = "coop loop claude --reread-prompts"
	tooLong := reviewPromptTooLong{setting: "signoff.prompt", vars: true, size: 130 << 10, own: 100<<10 + 1}
	got := captureStderr(t, func() { printReviewPromptTooLong(fmt.Errorf("build final-review round 1 prompt: %w", tooLong), reread) })
	for _, want := range []string{
		"✗ The final review prompt is too long",
		"      The review instructions alone are 130 KB, and a box takes at most 120 KB as one program argument.\n",
		"      signoff.prompt is 101 KB of them with its {loop.*} variables filled in.\n",
		"      The final review stopped; the tasks it has not reviewed still need it.\n",
		"\n  Set a shorter signoff.prompt in .agent/loop.yaml, then run: " + reread + "\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("failure is missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "Continue") {
		t.Errorf("failure names a command that fails the same way:\n%s", got)
	}
	for _, test := range []struct {
		name   string
		err    error
		reread string
	}{
		{"a fork loop", tooLong, ""},
		{"no project prompt", reviewPromptTooLong{setting: "signoff.prompt", size: 130 << 10}, reread},
		{"too long without the project prompt", reviewPromptTooLong{task: "task-b", setting: "signoff.prompt", size: 125 << 10, own: 2 << 10}, reread},
		{"another error", errors.New("the changes could not be read"), reread},
	} {
		if got := captureStderr(t, func() { printReviewPromptTooLong(test.err, test.reread) }); strings.Contains(got, "coop loop") {
			t.Errorf("%s: failure names a command:\n%s", test.name, got)
		}
	}

	tooLong = reviewPromptTooLong{task: "task-b", setting: "verify.prompt", size: 125 << 10, own: 10 << 10}
	got = captureStderr(t, func() { printVerifyPromptTooLong(tooLong, reread) })
	for _, want := range []string{
		"⚠ The final checks could not run",
		"      The review prompt for task task-b alone is 125 KB without its optional context, and a box takes at most 120 KB as one program argument.\n",
		"      verify.prompt is 10 KB of it.\n",
		"      The affected work remains unverified.\n",
		"\n  Set a shorter verify.prompt in .agent/loop.yaml, then run: " + reread + "\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("verification failure is missing %q:\n%s", want, got)
		}
	}
}

// A stage gives up its stored prompt for the one in .agent/loop.yaml only when the person running
// the loop asked, the two differ, and a shorter prompt can make the stage fit. A stored prompt that
// fits is the review the run promised its tasks, whatever loop.yaml says now.
func TestRereadsPromptOnlyWhereAShorterPromptCanFit(t *testing.T) {
	instructions := reviewPromptTooLong{setting: "signoff.prompt", size: 130 << 10, own: 100 << 10}
	for _, test := range []struct {
		name            string
		asked           bool
		stored, current string
		err             error
		want            bool
	}{
		{"instructions too long", true, "long", "short", instructions, true},
		{"one task too long", true, "long", "short", fmt.Errorf("build: %w", reviewPromptTooLong{task: "task-b", size: 125 << 10, own: 10 << 10}), true},
		{"not asked", false, "long", "short", instructions, false},
		{"the same prompt", true, "long", "long", instructions, false},
		{"a prompt that fits", true, "long", "short", nil, false},
		{"another error", true, "long", "short", errors.New("the changes could not be read"), false},
		{"no project prompt", true, "", "short", reviewPromptTooLong{size: 130 << 10}, false},
		{"too long without the project prompt", true, "long", "short", reviewPromptTooLong{task: "task-b", size: 125 << 10, own: 2 << 10}, false},
	} {
		if got := rereadsPrompt(test.asked, test.stored, test.current, test.err); got != test.want {
			t.Errorf("%s: rereadsPrompt = %v, want %v", test.name, got, test.want)
		}
	}
}

// A part's prompt says it is one part of the round, names only its own subjects in the header and
// the response format, and lists the round's other tasks, as many as fit their budget, apart from
// its own as context it does not review.
func TestReviewPartPromptNamesOnlyItsOwnTasks(t *testing.T) {
	repo := t.TempDir()
	queues := []string{".agent/tasks"}
	cs := loopChangeSet{rng: "base..head"}
	for _, id := range []string{"task-a", "task-b", "task-c", "task-d"} {
		cs.tasks = append(cs.tasks, taskChanges{id: id, commits: []commitInfo{{sha: "c-" + id, subject: "Change " + id}}, files: []string{id + ".go"}})
	}
	subjects := []string{"task-c — c", "task-d — d"}
	at := reviewPart{index: 2, count: 2, total: 4}

	prompt, err := reviewStage{repo: repo, queues: queues, cs: cs, health: newLoopHealth(), audits: newAuditEvidenceStore()}.build(subjects, at, nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := "This final review round covers 4 tasks in 2 parts, one reviewer each, because one prompt cannot name them all. This is part 2; the reviewers of the other parts review the other tasks.\n" +
		"The task(s) this run completed since the last accepted review — the ONLY tasks to review this pass:\n  - task-c — c\n  - task-d — d\n\n"; !strings.HasPrefix(prompt, want) {
		t.Fatalf("part prompt opening:\n%.600s\nwant:\n%s", prompt, want)
	}
	verify, err := reviewStage{repo: repo, queues: queues, prompt: "Run the e2e checks.", verify: true, cs: cs, health: newLoopHealth()}.build(taskIDsOf(subjects), at, nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := "This verification covers 4 tasks in 2 parts, one reviewer each, because one prompt cannot name them all. This is part 2; the reviewers of the other parts verify the other tasks.\n\nRun the e2e checks."; !strings.HasPrefix(verify, want) {
		t.Fatalf("verification part prompt opening:\n%.400s\nwant:\n%s", verify, want)
	}
	for name, text := range map[string]string{"review": prompt, "verification": verify} {
		format := text[strings.LastIndex(text, "FINAL RESPONSE FORMAT:"):]
		if !strings.Contains(format, "AUDIT EVIDENCE — task-c — gate:") || !strings.Contains(format, "AUDIT EVIDENCE — task-d — gate:") ||
			strings.Contains(format, "task-a") || strings.Contains(format, "task-b") {
			t.Fatalf("%s part response format names other tasks or misses its own:\n%s", name, format)
		}
		others := text[strings.Index(text, "Also in this range, not under review this pass:"):]
		if !strings.Contains(others, "- task-a — Change task-a\n") || !strings.Contains(others, "- task-b — Change task-b\n") ||
			strings.Contains(others, "- task-c — ") {
			t.Fatalf("%s part does not set the round's other tasks apart:\n%s", name, text)
		}
	}

	// A round an earlier run started: its parts cover what that run left.
	resumed := reviewPart{index: 1, count: 2, total: 16, resumed: true}
	if got, want := resumed.line("final review round", "review"), "This final review round started in an earlier run. Its remaining 16 tasks are in 2 parts, one reviewer each, because one prompt cannot name them all. This is part 1; the reviewers of the other parts review the other tasks.\n"; got != want {
		t.Fatalf("resumed part line:\n%s\nwant:\n%s", got, want)
	}
}

func TestReviewBannersNameThePart(t *testing.T) {
	for _, test := range []struct {
		name      string
		print     func()
		want, not []string
	}{
		{"review part", func() { printFinalReview(1, 5, "codex:test", 146, reviewPart{index: 2, count: 5, total: 726}) },
			[]string{"Final review · Round 1 of 5 · Part 2 of 5", "146 of 726\n"}, []string{"completed", "Remaining"}},
		{"resumed review part", func() {
			printFinalReview(1, 3, "codex:test", 8, reviewPart{index: 1, count: 2, total: 16, resumed: true})
		},
			[]string{"Final review · Round 1 of 3 · Remaining part 1 of 2", "8 of 16\n"}, []string{"completed"}},
		{"review", func() { printFinalReview(1, 5, "codex:test", 146, reviewPart{}) },
			[]string{"Final review · Round 1 of 5", "146 completed"}, []string{"Part", " of 146"}},
		{"verification part", func() { printVerification("codex:test", 3, reviewPart{index: 2, count: 3, total: 9}) },
			[]string{"Verification · Part 2 of 3", "3 of 9\n"}, []string{"completed"}},
		{"verification", func() { printVerification("codex:test", 3, reviewPart{}) },
			[]string{"Verification", "3 completed"}, []string{"Part"}},
	} {
		got := captureStderr(t, test.print)
		for _, want := range test.want {
			if !strings.Contains(got, want) {
				t.Errorf("%s banner is missing %q:\n%s", test.name, want, got)
			}
		}
		for _, not := range test.not {
			if strings.Contains(got, not) {
				t.Errorf("%s banner has %q:\n%s", test.name, not, got)
			}
		}
	}
}

// The live bar names the part a reviewer works on.
func TestReviewActivityNamesThePart(t *testing.T) {
	ids := []string{"task-a", "task-b"}
	for _, test := range []struct {
		part reviewPart
		want string
	}{
		{reviewPart{index: 2, count: 3, total: 9}, "signoff part 2/3: task-a +1"},
		{reviewPart{index: 1, count: 2, total: 16, resumed: true}, "signoff part 1/2: task-a +1"},
		{reviewPart{}, "signoff: task-a +1"},
	} {
		if got := reviewActivity(test.part.activity("signoff"), ids); got != test.want {
			t.Errorf("activity of %+v = %q, want %q", test.part, got, test.want)
		}
	}
}

// A later part's prompt grows with what the earlier parts did: a reopened task adds its line to
// every prompt after it. A stage whose parts were planned at the limit split what was left again
// into more parts, so its banners read "Part 1 of 2", then "Part 2 of 3". The first split leaves
// room for that growth, and a later split keeps the parts the first one planned while they fit.
func TestReviewPartsKeepThePlannedCountWhenLaterPromptsGrow(t *testing.T) {
	cs := loopChangeSet{rng: "base..head"}
	var subjects []string
	for i := range 24 {
		// Long IDs, so a part of fewer tasks is smaller by more than the reserve.
		id := fmt.Sprintf("2026-11-%04d-%s", i, strings.Repeat("y", 200))
		cs.tasks = append(cs.tasks, taskChanges{id: id})
		subjects = append(subjects, id+" — "+id)
	}
	health := newLoopHealth()
	stage := reviewStage{repo: t.TempDir(), queues: []string{".agent/tasks"}, cs: cs, health: health, audits: newAuditEvidenceStore()}
	// The loop's placement of the parts it has left, from part number `part` of the stage.
	placeFrom := func(part int) func(index, count int) reviewPart {
		return func(index, count int) reviewPart {
			if part == 1 && count == 1 {
				return reviewPart{}
			}
			return reviewPart{index: part - 1 + index, count: part - 1 + count, total: len(subjects)}
		}
	}
	// A project prompt that puts half the tasks 100 bytes under the limit: two parts fit, just.
	half := subjects[12:]
	stage.prompt = "x" // an empty project prompt drops the lines around it
	room := reviewPromptLimit - stage.floor(half, placeFrom(2)(1, 1)) - 100
	stage.prompt = strings.Repeat("x", 1+room)
	if size := stage.floor(half, placeFrom(2)(1, 1)); size != reviewPromptLimit-100 {
		t.Fatalf("the second half's smallest prompt is %d bytes, want %d: the padding missed", size, reviewPromptLimit-100)
	}

	parts, err := stage.split(subjects, 0, placeFrom(1))
	if err != nil || len(parts) < 3 {
		t.Fatalf("first split = %d parts, %v; want three or more, since two leave no room to grow", len(parts), err)
	}
	for i, p := range parts {
		if size := stage.floor(p, placeFrom(1)(i+1, len(parts))); size > reviewPromptLimit-reviewSplitReserve {
			t.Fatalf("part %d of the first split is %d bytes, which leaves less than the reserve", i+1, size)
		}
	}

	// Part 1 reopened a task. Every later prompt names it, so each is longer than it was planned.
	before := stage.floor(parts[1], placeFrom(2)(1, len(parts)-1))
	health.noteReopen(taskIDsOf(parts[0][:1]))
	grown := stage.floor(parts[1], placeFrom(2)(1, len(parts)-1)) - before
	if grown <= 0 || grown >= reviewSplitReserve {
		t.Fatalf("a reopened task grew a later prompt by %d bytes, want more than 0 and less than the reserve", grown)
	}
	rest := subjects[len(parts[0]):]
	later, err := stage.split(rest, len(parts)-1, placeFrom(2))
	if err != nil || len(later) != len(parts)-1 {
		t.Fatalf("the split after part 1 = %d parts, %v; want the %d the first split planned", len(later), err, len(parts)-1)
	}
	for i, p := range later {
		if !slices.Equal(p, parts[i+1]) {
			t.Fatalf("part %d changed its tasks after part 1: %v, planned %v", i+2, p, parts[i+1])
		}
	}

	// Growth that uses up part of the reserve: a later part no longer leaves the whole reserve
	// free, and still fits a box. A fresh split would take more parts; the planned ones are kept.
	largest := 0
	for i, p := range later {
		largest = max(largest, stage.floor(p, placeFrom(2)(i+1, len(later))))
	}
	stage.prompt += strings.Repeat("x", reviewPromptLimit-reviewSplitReserve-largest+1)
	if fresh, err := stage.split(rest, 0, placeFrom(2)); err != nil || len(fresh) <= len(later) {
		t.Fatalf("a fresh split into the reserve = %d parts, %v; want more than %d, or this check proves nothing", len(fresh), err, len(later))
	}
	if kept, err := stage.split(rest, len(parts)-1, placeFrom(2)); err != nil || len(kept) != len(parts)-1 {
		t.Fatalf("the split after the prompt grew into the reserve = %d parts, %v; want the planned %d", len(kept), err, len(parts)-1)
	}

	// Growth past the limit cannot be kept: the stage takes more parts, and each still fits a box.
	stage.prompt += strings.Repeat("x", 2*reviewSplitReserve)
	more, err := stage.split(rest, len(parts)-1, placeFrom(2))
	if err != nil || len(more) <= len(parts)-1 {
		t.Fatalf("the split after the prompt outgrew its parts = %d parts, %v; want more than %d", len(more), err, len(parts)-1)
	}
	for i, p := range more {
		if size := stage.floor(p, placeFrom(2)(i+1, len(more))); size > reviewPromptLimit {
			t.Fatalf("part %d is %d bytes, over the limit", i+2, size)
		}
	}
}
