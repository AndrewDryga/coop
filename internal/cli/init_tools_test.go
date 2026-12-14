package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/forkspace"
)

// fakeToolBox stands in for the container runtime: which images it holds, and what the box prints.
type fakeToolBox struct {
	readyErr error
	ids      map[string]string // image → ID; an image that is absent is not built
	anyID    string            // the ID of every image ids does not name, when set
	stdout   string
	runErr   error
	wait     bool // run returns only when the check's own time limit ends it

	runs   int
	script string
	repo   string
	image  string
}

func (f *fakeToolBox) ready(context.Context) error { return f.readyErr }

func (f *fakeToolBox) imageID(_ context.Context, image string) (string, bool) {
	if id, ok := f.ids[image]; ok {
		return id, true
	}
	return f.anyID, f.anyID != ""
}

func (f *fakeToolBox) run(ctx context.Context, repo, image, script string) (string, error) {
	f.runs++
	f.repo, f.image, f.script = repo, image, script
	if f.wait {
		<-ctx.Done()
		return "", ctx.Err()
	}
	return f.stdout, f.runErr
}

const testBaseImage = "coop-box:test"

// toolProject is a project whose box starts from testBaseImage, checked through fake.
func toolProject(t *testing.T, fake *fakeToolBox, files map[string]string) (*app, string) {
	t.Helper()
	a, repo := planFixture{files: files}.build(t)
	a.cfg.BaseImage = testBaseImage
	old := newToolBox
	newToolBox = func(*app) toolBox { return fake }
	t.Cleanup(func() { newToolBox = old })
	return a, repo
}

func checkToolsJSON(t *testing.T, a *app) (toolCheckJSON, int) {
	t.Helper()
	var out toolCheckJSON
	code := runInitJSON(t, a, []string{"--check-tools", "--json"}, &out)
	return out, code
}

func rowOf(t *testing.T, out toolCheckJSON, language string) toolRowJSON {
	t.Helper()
	for _, row := range out.Tools {
		if row.Language == language {
			return row
		}
	}
	t.Fatalf("no %s row in %+v", language, out.Tools)
	return toolRowJSON{}
}

var goAndNode = map[string]string{"go.mod": "module example.com/x\n\ngo 1.24\n", "package.json": "{}\n"}

func TestCheckToolsReportsFoundMissingAndFailed(t *testing.T) {
	fake := &fakeToolBox{anyID: "sha256:one", stdout: strings.Join([]string{
		"noise before the results",
		"RESULT go 127 timeout: failed to run command 'go': No such file or directory",
		"RESULT javascript 0 v24.11.1\x1b[31m",
		"RESULT javascript 0 a second answer is ignored",
		"RESULT ruby 1 ruby: broken install",
		"RESULT python 124 ",
		"RESULT rust 0 a language nobody asked about",
	}, "\n")}
	files := map[string]string{"Gemfile": "", "requirements.txt": ""}
	for name, body := range goAndNode {
		files[name] = body
	}
	a, repo := toolProject(t, fake, files)
	out, code := checkToolsJSON(t, a)
	if code != 1 || out.OK {
		t.Fatalf("a missing tool must exit 1 and say ok=false: code %d, ok %v", code, out.OK)
	}
	if out.Version != 1 || out.Root != repo || out.Image.Name != testBaseImage || out.Image.ID != "sha256:one" || out.CheckedAt == "" {
		t.Fatalf("header = %+v", out)
	}
	if len(out.Tools) != 4 {
		t.Fatalf("want a row per detected language, got %+v", out.Tools)
	}
	if fake.runs != 1 || fake.repo != repo || fake.image != testBaseImage {
		t.Fatalf("want one box of this project on its image: runs %d, repo %q, image %q", fake.runs, fake.repo, fake.image)
	}

	missing := rowOf(t, out, "go")
	wantNext := []string{`echo "golang 1.24.0" >> .tool-versions`, "coop init --stack asdf", "coop build --egress open"}
	if missing.State != toolMissing || missing.Output != "" || !slices.Equal(missing.Command, []string{"go", "version"}) {
		t.Fatalf("go row = %+v", missing)
	}
	if !slices.Equal(missing.Next, wantNext) || !slices.Equal(missing.Pins, []string{"golang 1.24.0"}) || missing.Option != "" {
		// Ruby and Python name no version, so --pin-tools cannot write the set and is not offered.
		t.Fatalf("go row advice = next %q, pins %q, option %q", missing.Next, missing.Pins, missing.Option)
	}
	if found := rowOf(t, out, "javascript"); found.State != toolFound || found.Output != "v24.11.1[31m" || len(found.Next) != 0 {
		t.Fatalf("javascript row = %+v", found)
	}
	if failed := rowOf(t, out, "ruby"); failed.State != toolFailed || failed.Output != "ruby: broken install" || failed.Reason != "Exit status 1." {
		t.Fatalf("ruby row = %+v", failed)
	}
	if slow := rowOf(t, out, "python"); slow.State != toolFailed || slow.Reason != "No answer within 10 seconds." {
		t.Fatalf("python row = %+v", slow)
	}

	// The script is Coop's own words: one fixed command per language, nothing from the project.
	for _, line := range []string{"probe 'go' 'go' 'version'", "probe 'javascript' 'node' '--version'", "probe 'ruby' 'ruby' '--version'", "probe 'python' 'python3' '--version'", `limit="timeout -k 2 10"`} {
		if !strings.Contains(fake.script, line) {
			t.Errorf("the script lacks %q:\n%s", line, fake.script)
		}
	}
	if strings.Contains(fake.script, repo) || strings.Contains(fake.script, "example.com") {
		t.Errorf("the script names something of the project:\n%s", fake.script)
	}
}

func TestCheckToolsExitsZeroWhenEveryToolAnswers(t *testing.T) {
	fake := &fakeToolBox{anyID: "sha256:one", stdout: "RESULT go 0 go version go1.24.0 linux/arm64\nRESULT javascript 0 v24.11.1\n"}
	a, _ := toolProject(t, fake, goAndNode)
	if out, code := checkToolsJSON(t, a); code != 0 || !out.OK {
		t.Fatalf("every tool found: code %d, %+v", code, out)
	}
}

func TestCheckToolsOffersPinToolsWhenEveryVersionIsKnown(t *testing.T) {
	fake := &fakeToolBox{anyID: "sha256:one", stdout: "RESULT go 127 \nRESULT javascript 0 v24.11.1\n"}
	a, _ := toolProject(t, fake, goAndNode)
	out, _ := checkToolsJSON(t, a)
	if row := rowOf(t, out, "go"); row.Option != "--pin-tools" || !slices.Equal(row.Pins, []string{"golang 1.24.0"}) {
		t.Fatalf("go row = %+v", row)
	}
}

func TestCheckToolsNamesTheVersionLineItCannotWrite(t *testing.T) {
	fake := &fakeToolBox{anyID: "sha256:one", stdout: "RESULT ruby 127 \n"}
	a, _ := toolProject(t, fake, map[string]string{"Gemfile": ""})
	out, _ := checkToolsJSON(t, a)
	row := rowOf(t, out, "ruby")
	if !slices.Equal(row.Pins, []string{"ruby <version>"}) || row.Option != "" || !slices.Equal(row.Next, []string{"coop init --stack asdf", "coop build --egress open"}) {
		t.Fatalf("ruby row = %+v", row)
	}
}

func TestCheckToolsPointsAtTheBoxDockerfileWhereTheProjectHasOne(t *testing.T) {
	fake := &fakeToolBox{anyID: "sha256:one", stdout: "RESULT go 127 \n"}
	a, _ := toolProject(t, fake, map[string]string{"go.mod": goAndNode["go.mod"], ".agent/Dockerfile": "FROM coop-box\n"})
	out, _ := checkToolsJSON(t, a)
	row := rowOf(t, out, "go")
	if row.Dockerfile != ".agent/Dockerfile" || len(row.Pins) != 0 || !slices.Equal(row.Next, []string{"coop build --egress open"}) {
		t.Fatalf("go row = %+v", row)
	}
}

func TestCheckToolsLeavesRowsUncheckedWhenNothingCanRun(t *testing.T) {
	cases := []struct {
		name     string
		fake     *fakeToolBox
		override string
		reason   string
		next     []string
	}{
		{name: "no runtime", fake: &fakeToolBox{readyErr: errors.New("no container runtime found\ninstall Docker")}, reason: "No container runtime found."},
		{name: "runtime stopped", fake: &fakeToolBox{readyErr: errors.New("Docker is not running")}, reason: "Docker is not running."},
		{name: "image not built", fake: &fakeToolBox{}, reason: "Image coop-box:test is not built.", next: []string{"coop build --egress open"}},
		{name: "override image absent", fake: &fakeToolBox{}, override: "mine:1", reason: "Image mine:1 from COOP_IMAGE is not on this host."},
		{name: "box did not start", fake: &fakeToolBox{anyID: "sha256:one", runErr: errors.New("mount refused\nmore")}, reason: "The box did not start: Mount refused."},
		{name: "box printed nothing", fake: &fakeToolBox{anyID: "sha256:one"}, reason: "The box printed no result."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, repo := toolProject(t, tc.fake, goAndNode)
			a.cfg.ImageOverride = tc.override
			out, code := checkToolsJSON(t, a)
			if code != 1 || out.OK || len(out.Tools) != 2 {
				t.Fatalf("code %d, %+v", code, out)
			}
			for _, row := range out.Tools {
				if row.State != toolUnchecked || row.Reason != tc.reason || !slices.Equal(row.Next, append([]string{}, tc.next...)) {
					t.Errorf("row = %+v, want unchecked %q next %q", row, tc.reason, tc.next)
				}
			}
			if tc.fake.runs != 0 && tc.fake.anyID == "" {
				t.Errorf("a box ran although nothing could be checked")
			}
			// Nothing was checked, so nothing is saved for the plan to show.
			if _, err := forkspace.OpenStateRoot(repo, toolCheckFolder, false); err == nil {
				t.Errorf("an unchecked result was saved")
			}
		})
	}
}

func TestCheckToolsStopsAtItsTimeLimit(t *testing.T) {
	fake := &fakeToolBox{anyID: "sha256:one", wait: true}
	a, repo := toolProject(t, fake, goAndNode)
	ctx, cancel := context.WithTimeout(context.Background(), 0)
	defer cancel()
	out := a.checkTools(ctx, repo, fake)
	for _, row := range out.Tools {
		if row.State != toolUnchecked || row.Reason != "The check stopped after 2 minutes." {
			t.Errorf("row = %+v", row)
		}
	}
}

func TestCheckToolsWithNoKnownLanguageStartsNoBox(t *testing.T) {
	fake := &fakeToolBox{readyErr: errors.New("never asked")}
	a, _ := toolProject(t, fake, map[string]string{"README.md": "x\n"})
	out, code := checkToolsJSON(t, a)
	if code != 0 || !out.OK || len(out.Tools) != 0 || fake.runs != 0 {
		t.Fatalf("code %d, runs %d, %+v", code, fake.runs, out)
	}
}

func TestCheckToolsTakesOnlyJSON(t *testing.T) {
	fake := &fakeToolBox{anyID: "sha256:one"}
	a, _ := toolProject(t, fake, goAndNode)
	for _, args := range [][]string{{"--check-tools", "--plan", "--json"}, {"--agents", "codex", "--check-tools"}, {"--check-tools", "--pin-tools"}} {
		code, err := a.cmdInit(args)
		if code != 2 || err == nil || !strings.Contains(err.Error(), "--check-tools takes only --json") {
			t.Errorf("coop init %v = (%d, %v)", args, code, err)
		}
	}
	if fake.runs != 0 {
		t.Fatalf("a refused command started a box")
	}
}

func TestCheckToolsPrintsRowsOfFacts(t *testing.T) {
	fake := &fakeToolBox{anyID: "sha256:one", stdout: "RESULT go 127 \nRESULT javascript 0 v24.11.1\nRESULT ruby 3 ruby: broken install\n"}
	a, _ := toolProject(t, fake, map[string]string{"go.mod": goAndNode["go.mod"], "package.json": "{}\n", "Gemfile": ""})
	var code int
	var err error
	text := captureStderr(t, func() { code, err = a.cmdInit([]string{"--check-tools"}) })
	if code != 1 || err != nil {
		t.Fatalf("coop init --check-tools = (%d, %v)\n%s", code, err, text)
	}
	want := strings.Join([]string{
		"Tools in this project's box",
		"  Image: coop-box:test",
		"",
		"  Go          missing    go version",
		`    → echo "golang 1.24.0" >> .tool-versions`,
		"    → coop init --stack asdf",
		"    → coop build --egress open",
		"  JavaScript  found      v24.11.1",
		"  Ruby        failed     ruby --version: Exit status 3. ruby: broken install",
		"",
	}, "\n")
	if text != want {
		t.Fatalf("output:\n%s\nwant:\n%s", text, want)
	}
}

// planToolCheck is tool_check and the digest of the plan for a.
func planToolCheck(t *testing.T, a *app) (*toolCheckJSON, string) {
	t.Helper()
	var plan struct {
		Ready     bool           `json:"ready"`
		Digest    string         `json:"digest"`
		ToolCheck *toolCheckJSON `json:"tool_check"`
	}
	if code := runInitJSON(t, a, []string{"--plan", "--json", "--agents", "codex"}, &plan); code != 0 || !plan.Ready {
		t.Fatalf("plan: code %d, ready %v", code, plan.Ready)
	}
	return plan.ToolCheck, plan.Digest
}

func TestPlanShowsTheToolCheckOnlyWhileItStillMatches(t *testing.T) {
	results := "RESULT go 127 \nRESULT javascript 0 v24.11.1\n"
	rewrite := func(rel, body string) func(*testing.T, *app, string, *fakeToolBox) {
		return func(t *testing.T, _ *app, repo string, _ *fakeToolBox) {
			path := filepath.Join(repo, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	cases := []struct {
		name   string
		files  map[string]string
		change func(*testing.T, *app, string, *fakeToolBox)
		kept   bool
	}{
		{name: "nothing changed", change: func(*testing.T, *app, string, *fakeToolBox) {}, kept: true},
		{name: "the image was rebuilt", change: func(_ *testing.T, _ *app, _ string, f *fakeToolBox) { f.anyID = "sha256:two" }},
		{name: "the image is gone", change: func(_ *testing.T, _ *app, _ string, f *fakeToolBox) { f.anyID = "" }},
		{name: "another image is selected", change: func(_ *testing.T, a *app, _ string, _ *fakeToolBox) { a.cfg.ImageOverride = "mine:1" }},
		{name: "the runtime does not answer", change: func(_ *testing.T, _ *app, _ string, f *fakeToolBox) { f.readyErr = errors.New("stopped") }},
		{name: ".tool-versions changed", files: map[string]string{".agent/Dockerfile": "FROM coop-box\n", ".tool-versions": "nodejs 24.11.1\n"},
			change: rewrite(".tool-versions", "nodejs 24.11.0\n")},
		{name: "the box Dockerfile changed", files: map[string]string{".agent/Dockerfile": "FROM coop-box\n"},
			change: rewrite(".agent/Dockerfile", "FROM coop-box\nRUN true\n")},
		{name: "the tool list changed", change: rewrite("Gemfile", "")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			files := map[string]string{}
			for _, set := range []map[string]string{goAndNode, tc.files} {
				for name, body := range set {
					files[name] = body
				}
			}
			fake := &fakeToolBox{anyID: "sha256:one", stdout: results}
			a, repo := toolProject(t, fake, files)
			before, digest := planToolCheck(t, a)
			if before != nil {
				t.Fatalf("a project nobody checked shows tool_check: %+v", before)
			}
			checked, _ := checkToolsJSON(t, a)
			shown, after := planToolCheck(t, a)
			if shown == nil || shown.CheckedAt != checked.CheckedAt || rowOf(t, *shown, "go").State != toolMissing || rowOf(t, *shown, "javascript").Output != "v24.11.1" {
				t.Fatalf("the plan after a check shows %+v, want %+v", shown, checked)
			}
			if after != digest {
				t.Fatalf("the check changed the plan's digest: %s, was %s", after, digest)
			}
			tc.change(t, a, repo, fake)
			if got, _ := planToolCheck(t, a); (got != nil) != tc.kept {
				t.Fatalf("after %q the plan shows tool_check=%v, want shown=%v", tc.name, got != nil, tc.kept)
			}
		})
	}
}

// A result is not saved when the image changed while the box ran: the rows describe neither image.
func TestCheckToolsDoesNotSaveAcrossAnImageChange(t *testing.T) {
	fake := &changingToolBox{fakeToolBox: fakeToolBox{anyID: "sha256:one", stdout: "RESULT go 0 go version go1.24.0\n"}}
	a, repo := planFixture{files: map[string]string{"go.mod": goAndNode["go.mod"]}}.build(t)
	a.cfg.BaseImage = testBaseImage
	if out := a.checkTools(context.Background(), repo, fake); !out.OK {
		t.Fatalf("check = %+v", out)
	}
	if _, err := forkspace.OpenStateRoot(repo, toolCheckFolder, false); err == nil {
		t.Fatal("a result was saved although the image changed during the check")
	}
}

type changingToolBox struct{ fakeToolBox }

func (f *changingToolBox) run(ctx context.Context, repo, image, script string) (string, error) {
	f.anyID = "sha256:two"
	return f.fakeToolBox.run(ctx, repo, image, script)
}

// A pin the image was not built with fails through asdf's shim; the row says why and gives the build.
func TestCheckToolsSendsAStalePinToTheBuild(t *testing.T) {
	fake := &fakeToolBox{anyID: "sha256:one", stdout: "RESULT go 126 No version is set for command go\n"}
	a, _ := toolProject(t, fake, map[string]string{"go.mod": goAndNode["go.mod"], ".tool-versions": "golang 1.22.0\n"})
	out, code := checkToolsJSON(t, a)
	row := rowOf(t, out, "go")
	if code != 1 || row.State != toolFailed || row.Reason != "The image was built before .tool-versions named this version." ||
		!slices.Equal(row.Next, []string{"coop build --egress open"}) {
		t.Fatalf("stale pin row = %+v (exit %d)", row, code)
	}
}
