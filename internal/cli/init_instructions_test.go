package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/scaffold"
	"github.com/AndrewDryga/coop/internal/ui"
)

// ownInstructionsFixture is a project that wrote its own instructions and services before Coop:
// its AGENTS.md, a CLAUDE.md that is a file of its own, and a Compose file.
var ownInstructionsFixture = planFixture{agent: "claude", files: map[string]string{
	"AGENTS.md":          "# Our rules\n\nRun `make test` before every commit.\n",
	"CLAUDE.md":          "Read AGENTS.md first.\n",
	"docker-compose.yml": "services:\n  redis:\n    image: redis:7\n",
}}

func ownFiles(t *testing.T, repo string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for rel := range ownInstructionsFixture.files {
		data, err := os.ReadFile(filepath.Join(repo, rel))
		if err != nil {
			t.Fatal(err)
		}
		out[rel] = string(data)
	}
	return out
}

func runInit(t *testing.T, a *app, args ...string) (string, int, error) {
	t.Helper()
	var code int
	var err error
	out := captureStderr(t, func() { code, err = a.cmdInit(args) })
	return out, code, err
}

// coop init keeps a project's own AGENTS.md unless the person asks with --add-instructions, sees
// the section and says yes. Declining changes nothing; saying yes keeps the project's bytes and
// adds the section once; setting up again adds nothing; CLAUDE.md and the Compose file stay as
// they were throughout.
func TestInitAddsInstructionsOnlyOnAYes(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	hermeticGit(t)
	a, repo := ownInstructionsFixture.build(t)
	own := ownInstructionsFixture.files
	text := scaffold.ProposeInstructions(repo).Text
	unchanged := func(step string) {
		t.Helper()
		for rel, got := range ownFiles(t, repo) {
			if got != own[rel] {
				t.Fatalf("%s changed %s:\n%q", step, rel, got)
			}
		}
	}

	out, code, err := runInit(t, a, "--services", "none")
	if code != 0 || err != nil {
		t.Fatalf("init = (%d, %v)\n%s", code, err, out)
	}
	unchanged("a plain init")
	for _, want := range []string{"Coop kept your AGENTS.md", "run coop init --add-instructions."} {
		if !strings.Contains(out, want) {
			t.Errorf("a plain init does not say %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "aside") || strings.Contains(out, scaffold.InstructionsStart) {
		t.Errorf("a plain init still says to move the file, or prints the section unasked:\n%s", out)
	}

	// Without a terminal nobody can be shown the text, so nothing is added.
	if out, code, err = runInit(t, a, "--add-instructions"); code != 2 || err == nil || !strings.Contains(err.Error(), "requires a terminal") {
		t.Fatalf("without a terminal = (%d, %v)\n%s", code, err, out)
	}
	unchanged("a run without a terminal")

	for _, answer := range []string{"n", "", "maybe"} {
		typedAnswers(t, answer)
		out, code, err = runInit(t, a, "--add-instructions")
		if code != 0 || err != nil {
			t.Fatalf("declined with %q = (%d, %v)\n%s", answer, code, err, out)
		}
		unchanged(fmt.Sprintf("declining with %q", answer))
		if !strings.Contains(out, "AGENTS.md: not changed") {
			t.Errorf("declining with %q does not say the file was kept:\n%s", answer, out)
		}
	}
	// A closed terminal is a decline too.
	typedAnswers(t)
	if out, code, err = runInit(t, a, "--add-instructions"); code != 0 || err != nil {
		t.Fatalf("closed stdin = (%d, %v)\n%s", code, err, out)
	}
	unchanged("a closed terminal")
	// The preview is the whole section, line for line, before the question.
	asked := strings.Index(out, "to AGENTS.md? [y/N]: ")
	for _, line := range strings.Split(strings.TrimRight(text, "\n"), "\n") {
		if at := strings.Index(out, "  "+line+"\n"); at < 0 || at > asked {
			t.Fatalf("the preview lacks the line %q before the question:\n%s", line, out)
		}
	}

	typedAnswers(t, "y")
	out, code, err = runInit(t, a, "--add-instructions")
	if code != 0 || err != nil {
		t.Fatalf("accepted = (%d, %v)\n%s", code, err, out)
	}
	if !strings.Contains(out, "AGENTS.md: Coop's instructions added after your text") {
		t.Errorf("accepting does not report the addition:\n%s", out)
	}
	added := own["AGENTS.md"] + "\n" + text
	if got := ownFiles(t, repo); got["AGENTS.md"] != added || got["CLAUDE.md"] != own["CLAUDE.md"] || got["docker-compose.yml"] != own["docker-compose.yml"] {
		t.Fatalf("after a yes the files are:\n%q", got)
	}

	// A repeated setup, with the option or without, asks nothing and adds nothing.
	for _, args := range [][]string{{"--add-instructions"}, nil} {
		typedAnswers(t, "y")
		out, code, err = runInit(t, a, args...)
		if code != 0 || err != nil {
			t.Fatalf("init %v again = (%d, %v)\n%s", args, code, err, out)
		}
		if got := ownFiles(t, repo); got["AGENTS.md"] != added || strings.Count(got["AGENTS.md"], scaffold.InstructionsStart) != 1 {
			t.Fatalf("init %v again changed AGENTS.md:\n%q", args, got["AGENTS.md"])
		}
		if strings.Contains(out, "[y/N]") || strings.Contains(out, "Coop kept your AGENTS.md") {
			t.Errorf("init %v again asked or warned:\n%s", args, out)
		}
		if len(args) > 0 && !strings.Contains(out, "AGENTS.md: Coop's instructions already present") {
			t.Errorf("init %v again does not say the section is there:\n%s", args, out)
		}
	}
}

// A first init with --add-instructions and a yes adds the section in that run and has nothing left
// to warn about.
func TestFirstInitAddsInstructionsOnAYes(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	hermeticGit(t)
	a, repo := ownInstructionsFixture.build(t)
	own := ownInstructionsFixture.files
	typedAnswers(t, "", "", "yes") // no languages, no services, then the addition
	out, code, err := runInit(t, a, "--add-instructions")
	if code != 0 || err != nil {
		t.Fatalf("init = (%d, %v)\n%s", code, err, out)
	}
	got := ownFiles(t, repo)
	if !strings.HasPrefix(got["AGENTS.md"], own["AGENTS.md"]) || strings.Count(got["AGENTS.md"], scaffold.InstructionsEnd) != 1 {
		t.Errorf("AGENTS.md after the first init:\n%q", got["AGENTS.md"])
	}
	if got["CLAUDE.md"] != own["CLAUDE.md"] || got["docker-compose.yml"] != own["docker-compose.yml"] {
		t.Errorf("the first init changed the project's other files: %q", got)
	}
	if !strings.Contains(out, "✓ Coop project created") || strings.Contains(out, "Coop kept your AGENTS.md") {
		t.Errorf("the first init's result:\n%s", out)
	}
}

// editingTerminal answers yes after changing AGENTS.md, as an editor that saves while the question
// is on screen does.
type editingTerminal struct {
	path string
	done bool
}

func (r *editingTerminal) Read(p []byte) (int, error) {
	if r.done {
		return 0, io.EOF
	}
	r.done = true
	if err := os.WriteFile(r.path, []byte("# Our rules\n\nSaved while the question was open.\n"), 0o644); err != nil {
		return 0, err
	}
	return copy(p, "y\n"), nil
}

// A yes covers the file that was shown. One saved again before the write is kept as saved, and the
// run stops so the person sees a new preview.
func TestInitRefusesInstructionsForAFileChangedAfterThePreview(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	hermeticGit(t)
	a, repo := ownInstructionsFixture.build(t)
	path := filepath.Join(repo, "AGENTS.md")
	// Set up first, so the one question of the next run is the addition.
	if out, code, err := runInit(t, a); code != 0 || err != nil {
		t.Fatalf("init = (%d, %v)\n%s", code, err, out)
	}
	before := treeText(t, repo)
	t.Cleanup(stub(&initInput, io.Reader(&editingTerminal{path: path})))
	out, code, err := runInit(t, a, "--add-instructions")
	var failure *ui.UsageError
	if code != 1 || !errors.As(err, &failure) || failure.Cause != "AGENTS.md changed after the preview." {
		t.Fatalf("init = (%d, %v)\n%s", code, err, out)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "# Our rules\n\nSaved while the question was open.\n" {
		t.Errorf("AGENTS.md = %q, %v", data, err)
	}
	delete(before, "AGENTS.md")
	after := treeText(t, repo)
	delete(after, "AGENTS.md")
	if diff := initTextChange(before, after); diff != "" {
		t.Errorf("the stopped run wrote to the project: %s", diff)
	}
}

// Where Coop will not edit the file, --add-instructions stops before any write, says why, and
// prints the section to add by hand.
func TestInitOffersInstructionsItCannotPlaceForReview(t *testing.T) {
	text := scaffold.ProposeInstructions(t.TempDir()).Text
	for name, tc := range map[string]struct {
		setup func(t *testing.T, repo string)
		cause string
	}{
		"a link": {func(t *testing.T, repo string) {
			if err := os.Rename(filepath.Join(repo, "AGENTS.md"), filepath.Join(repo, "docs.md")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("docs.md", filepath.Join(repo, "AGENTS.md")); err != nil {
				t.Fatal(err)
			}
		}, "AGENTS.md is a link, and Coop edits only a regular file."},
		"the section, edited": {func(t *testing.T, repo string) {
			edited := strings.Replace(text, "One implemented task = one commit", "Commit when you like", 1)
			if err := os.WriteFile(filepath.Join(repo, "AGENTS.md"), []byte("# Our rules\n\n"+edited), 0o644); err != nil {
				t.Fatal(err)
			}
		}, "AGENTS.md already has a Coop instructions section, and its text differs from the one this Coop adds."},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			hermeticGit(t)
			a, repo := ownInstructionsFixture.build(t)
			tc.setup(t, repo)
			before := treeText(t, repo)
			typedAnswers(t, "y")
			out, code, err := runInit(t, a, "--add-instructions")
			var failure *ui.UsageError
			if code != 1 || !errors.As(err, &failure) || failure.Cause != tc.cause {
				t.Fatalf("init = (%d, %v)\n%s", code, err, out)
			}
			var rows []string
			for _, row := range failure.Rows {
				rows = append(rows, row[1])
			}
			if shown := strings.Join(rows, "\n") + "\n"; !strings.Contains(shown, "\n"+text) || !strings.Contains(shown, "No files were changed.") {
				t.Errorf("the refusal does not offer the whole section:\n%s", shown)
			}
			if diff := initTextChange(before, treeText(t, repo)); diff != "" {
				t.Errorf("the refusal wrote to the project: %s", diff)
			}
		})
	}
}

func agentsChange(plan *initPlanJSON) *initChangeJSON {
	for i, ch := range plan.Changes {
		if ch.Path == "AGENTS.md" {
			return &plan.Changes[i]
		}
	}
	return nil
}

// The plan names the choice and carries the section; only --add-instructions puts AGENTS.md among
// the changes, with the file before and after. A plan made without it leaves the file alone, a
// file edited after the preview refuses the write, and once added there is no choice left.
func TestInitPlanPreviewsAddedInstructions(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	hermeticGit(t)
	a, repo := ownInstructionsFixture.build(t)
	own := ownInstructionsFixture.files
	path := filepath.Join(repo, "AGENTS.md")

	var plain, chosen initPlanJSON
	runInitJSON(t, a, []string{"--plan", "--json"}, &plain)
	runInitJSON(t, a, []string{"--plan", "--json", "--add-instructions"}, &chosen)
	text := scaffold.ProposeInstructions(repo).Text
	want := initInstructionsJSON{Path: "AGENTS.md", Available: true, Option: "--add-instructions", Text: text}
	if got := plain.Choices.Instructions; got == nil || *got != want || agentsChange(&plain) != nil {
		t.Fatalf("plan without the option: choice %+v, change %+v", got, agentsChange(&plain))
	}
	want.Selected = true
	change := agentsChange(&chosen)
	if got := chosen.Choices.Instructions; got == nil || *got != want || change == nil || chosen.Digest == plain.Digest {
		t.Fatalf("plan with the option: choice %+v, change %+v", got, change)
	}
	if change.Action != "change" || change.Before == nil || *change.Before != own["AGENTS.md"] || change.After == nil || *change.After != own["AGENTS.md"]+"\n"+text {
		t.Fatalf("the AGENTS.md change is not the project's text then the section: %+v", change)
	}
	if len(chosen.Changes) != len(plain.Changes)+1 {
		t.Errorf("the option changed more than AGENTS.md: %d changes against %d", len(chosen.Changes), len(plain.Changes))
	}
	for _, n := range chosen.Notices {
		if n.Headline == "Coop kept your AGENTS.md" {
			t.Errorf("the plan that adds the section still warns: %+v", n)
		}
	}
	for rel, got := range ownFiles(t, repo) {
		if got != own[rel] {
			t.Fatalf("planning changed %s", rel)
		}
	}

	// The digest of the plan without the option cannot add the section.
	var applied initApplyJSON
	if code := runInitJSON(t, a, []string{"--apply", plain.Digest, "--json", "--add-instructions"}, &applied); code != 1 || !applied.Stale || applied.Applied {
		t.Fatalf("applying the plain digest with the option = exit %d, %+v", code, applied)
	}
	// An edit after the preview refuses the write and returns the preview of the file as it is.
	edited := own["AGENTS.md"] + "One more rule.\n"
	if err := os.WriteFile(path, []byte(edited), 0o644); err != nil {
		t.Fatal(err)
	}
	applied = initApplyJSON{}
	if code := runInitJSON(t, a, []string{"--apply", chosen.Digest, "--json", "--add-instructions"}, &applied); code != 1 || !applied.Stale || applied.Applied || applied.Plan == nil {
		t.Fatalf("a stale apply = exit %d, %+v", code, applied)
	}
	if data, _ := os.ReadFile(path); string(data) != edited || pathExists(filepath.Join(repo, ".agent")) {
		t.Fatalf("a stale apply wrote to the project: %q", data)
	}
	if fresh := agentsChange(applied.Plan); fresh == nil || fresh.Before == nil || *fresh.Before != edited {
		t.Fatalf("the fresh preview does not show the edited file: %+v", fresh)
	}
	var done initApplyJSON
	if code := runInitJSON(t, a, []string{"--apply", applied.Plan.Digest, "--json", "--add-instructions"}, &done); code != 0 || !done.Applied || len(done.Differences) != 0 {
		t.Fatalf("applying the fresh preview = exit %d, %+v", code, done)
	}
	got := ownFiles(t, repo)
	if got["AGENTS.md"] != edited+"\n"+text || got["CLAUDE.md"] != own["CLAUDE.md"] || got["docker-compose.yml"] != own["docker-compose.yml"] {
		t.Fatalf("after applying: %q", got)
	}

	// Set up again: nothing to choose, nothing to change.
	var again initPlanJSON
	runInitJSON(t, a, []string{"--plan", "--json", "--add-instructions"}, &again)
	if again.Choices.Instructions != nil || agentsChange(&again) != nil {
		t.Errorf("a second plan offers the addition again: %+v, %+v", again.Choices.Instructions, agentsChange(&again))
	}
}

// Applying the plan made without the option is the decline: the file keeps its bytes.
func TestInitApplyWithoutTheOptionKeepsInstructions(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	hermeticGit(t)
	a, repo := ownInstructionsFixture.build(t)
	var plan initPlanJSON
	runInitJSON(t, a, []string{"--plan", "--json"}, &plan)
	var applied initApplyJSON
	if code := runInitJSON(t, a, []string{"--apply", plan.Digest, "--json"}, &applied); code != 0 || !applied.Applied {
		t.Fatalf("apply = exit %d, %+v", code, applied)
	}
	for rel, got := range ownFiles(t, repo) {
		if got != ownInstructionsFixture.files[rel] {
			t.Errorf("applying without the option changed %s: %q", rel, got)
		}
	}
	// The project is set up now, and the choice is still there to take later.
	var later initPlanJSON
	runInitJSON(t, a, []string{"--plan", "--json"}, &later)
	if got := later.Choices.Instructions; !later.Initialized || got == nil || !got.Available || got.Selected {
		t.Errorf("the set-up project's plan: %+v", got)
	}
}

// A file Coop will not edit is in the plan with the reason and the text, and no change to it,
// whether or not the option was passed.
func TestInitPlanExplainsInstructionsItCannotPlace(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	hermeticGit(t)
	a, repo := ownInstructionsFixture.build(t)
	text := scaffold.ProposeInstructions(repo).Text
	body := "# Our rules\n\n" + strings.Replace(text, scaffold.InstructionsEnd+"\n", "", 1)
	if err := os.WriteFile(filepath.Join(repo, "AGENTS.md"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"--plan", "--json"}, {"--plan", "--json", "--add-instructions"}} {
		var plan initPlanJSON
		runInitJSON(t, a, args, &plan)
		got := plan.Choices.Instructions
		if got == nil || got.Available || got.Text != text || !strings.Contains(got.Reason, "its text differs") || agentsChange(&plan) != nil {
			t.Errorf("plan %v: choice %+v, change %+v", args, got, agentsChange(&plan))
		}
	}
	if data, _ := os.ReadFile(filepath.Join(repo, "AGENTS.md")); string(data) != body {
		t.Errorf("planning changed AGENTS.md: %q", data)
	}
}

// A linked AGENTS.md does not stop the plan. It is the choice Coop cannot take, with the reason,
// and neither the plan nor applying it follows, replaces or writes through the link.
func TestInitPlanReportsALinkedInstructionsFile(t *testing.T) {
	const reason = "AGENTS.md is a link, and Coop edits only a regular file."
	for name, outside := range map[string]bool{"to a file in the project": false, "to a file outside the project": true} {
		for _, option := range [][]string{nil, {"--add-instructions"}} {
			t.Run(name+" "+strings.Join(option, ""), func(t *testing.T) {
				t.Setenv("XDG_STATE_HOME", t.TempDir())
				hermeticGit(t)
				a, repo := planFixture{agent: "claude", files: map[string]string{"docs/rules.md": "# Our rules\n"}}.build(t)
				target, named := "docs/rules.md", filepath.Join(repo, "docs", "rules.md")
				if outside {
					named = filepath.Join(t.TempDir(), "rules.md")
					target = named
					if err := os.WriteFile(named, []byte("# Our rules\n"), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.Symlink(target, filepath.Join(repo, "AGENTS.md")); err != nil {
					t.Fatal(err)
				}
				kept := func(step string) {
					t.Helper()
					if got, err := os.Readlink(filepath.Join(repo, "AGENTS.md")); err != nil || got != target {
						t.Fatalf("%s: AGENTS.md is no longer the project's link: %q, %v", step, got, err)
					}
					if data, err := os.ReadFile(named); err != nil || string(data) != "# Our rules\n" {
						t.Fatalf("%s wrote through the link: %q, %v", step, data, err)
					}
				}
				before := treeText(t, repo)
				var plan initPlanJSON
				if code := runInitJSON(t, a, append([]string{"--plan", "--json"}, option...), &plan); code != 0 || !plan.Ready {
					t.Fatalf("plan = exit %d, ready %v", code, plan.Ready)
				}
				want := initInstructionsJSON{Path: "AGENTS.md", Selected: option != nil, Option: "--add-instructions", Reason: reason, Text: scaffold.ProposeInstructions(repo).Text}
				if got := plan.Choices.Instructions; got == nil || *got != want {
					t.Fatalf("choice = %+v, want %+v", got, want)
				}
				if ch := agentsChange(&plan); ch != nil {
					t.Fatalf("the plan changes the linked AGENTS.md: %+v", ch)
				}
				if len(plan.Changes) == 0 {
					t.Fatal("the plan sets nothing up")
				}
				if diff := initTextChange(before, treeText(t, repo)); diff != "" {
					t.Fatalf("planning wrote to the project: %s", diff)
				}
				kept("the plan")

				var applied initApplyJSON
				if code := runInitJSON(t, a, append([]string{"--apply", plan.Digest, "--json"}, option...), &applied); code != 0 || !applied.Applied || len(applied.Differences) != 0 {
					t.Fatalf("apply = exit %d, %+v", code, applied)
				}
				kept("the apply")
				if !pathExists(filepath.Join(repo, ".agent", "tasks")) {
					t.Error("the apply did not set the project up")
				}
				// The set-up project still reports the link.
				var later initPlanJSON
				runInitJSON(t, a, []string{"--plan", "--json"}, &later)
				if got := later.Choices.Instructions; !later.Initialized || got == nil || got.Available || got.Reason != reason {
					t.Errorf("the set-up project's plan: %+v", got)
				}
				kept("a second plan")
			})
		}
	}
}

func TestInitAddInstructionsUsage(t *testing.T) {
	a := initAppOnDocker(t.TempDir(), t.TempDir())
	code, err := a.cmdInit([]string{"--check", "--json", "--add-instructions"})
	if code != 2 || err == nil || !strings.Contains(err.Error(), "--add-instructions cannot be used with --check") {
		t.Errorf("--check with --add-instructions = (%d, %v)", code, err)
	}
}
