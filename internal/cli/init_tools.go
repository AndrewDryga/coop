package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/scaffold"
	"github.com/AndrewDryga/coop/internal/ui"
)

// `coop init --check-tools [--json]` answers what the plan's `ready` does not: whether the box this
// project starts can run the project's languages. It runs each detected language's version command
// (scaffold.ToolProbes) in one box with no network access and lists what answered. That box runs the
// image the project's agents run: for a project whose network access is filtered, the image a filtered
// launch picks, started through the filtered launcher with no allowed destination; otherwise the image
// an offline run starts.
//
// The commands are fixed in Coop. Nothing of the project runs, on the host or in the box, and the
// check builds no image, sets up no host and installs nothing: an image that is not built, or a
// filtered box that cannot start reaching nothing, leaves every row unchecked. It never checks
// another image instead.
// The last result is saved in Coop's private state for the project, and coop init --plan --json
// shows it as tool_check while the image and the project's requirements are the ones it was
// checked against.

const (
	toolCommandLimit = 10 * time.Second // one version command
	toolCheckLimit   = 2 * time.Minute  // the whole check, the box's start included
	toolOutputLimit  = 200              // characters kept of a command's first line

	toolCheckFolder = "tool-check" // inside the project's private state folder
	toolCheckFile   = "result.json"
	toolCheckScript = "/coop-tool-check.sh"
)

// The four states of a row.
const (
	toolFound     = "found"     // the command ran and exited 0; Output is its first line
	toolMissing   = "missing"   // the command is not on the box's PATH
	toolFailed    = "failed"    // the command is there, and it exited non-zero or did not answer in time
	toolUnchecked = "unchecked" // nothing ran; Reason says why
)

// toolCheckJSON is coop init --check-tools --json, and tool_check in coop init --plan --json.
type toolCheckJSON struct {
	Version   int                `json:"version"`
	Root      string             `json:"root"`
	CheckedAt string             `json:"checked_at"`
	Image     toolCheckImageJSON `json:"image"`
	// OK is true when every tool was found. It is also true for a project with no known language.
	OK    bool          `json:"ok"`
	Tools []toolRowJSON `json:"tools"`
}

type toolCheckImageJSON struct {
	Name string `json:"name"`
	// ID is the image the box ran, absent when it is not built or the runtime does not report one.
	ID string `json:"id,omitempty"`
}

type toolRowJSON struct {
	Language string   `json:"language"`
	Name     string   `json:"name"`
	Command  []string `json:"command"`
	State    string   `json:"state"`
	// Output is the first line the command printed, for found and failed.
	Output string `json:"output,omitempty"`
	// Reason says why a row is failed or unchecked.
	Reason string `json:"reason,omitempty"`
	// Pins are the .tool-versions lines that add a missing tool; "<version>" stands where the
	// project names no version.
	Pins []string `json:"pins,omitempty"`
	// Option is what to add to coop init --plan and --apply so that Coop writes Pins.
	Option string `json:"option,omitempty"`
	// Dockerfile is the box Dockerfile to add a missing tool to, where .tool-versions does not decide.
	Dockerfile string `json:"dockerfile,omitempty"`
	// Next are the commands to run, in order.
	Next []string `json:"next"`
}

// toolBox is what the check asks of the container runtime. Tests replace it.
type toolBox interface {
	// ready reports a runtime that answers, or why there is none.
	ready(ctx context.Context) error
	// imageID is the image's ID and whether the runtime holds the image.
	imageID(ctx context.Context, image string) (id string, built bool)
	// filteredImage is the name of the image a filtered launch of repo runs. It starts nothing.
	filteredImage(ctx context.Context, repo string) (string, error)
	// isolate admits a filtered launch of repo whose box may reach nothing, and returns it with the
	// name and ID of the image it runs, both from the launch's qualification.
	isolate(ctx context.Context, repo string) (launch *box.CapturedEgress, name, id string, err error)
	// run starts one box of repo on image, runs script in it and returns what it printed. With no
	// launch the box is offline; with one it is the filtered box isolate admitted, and image its ID.
	run(ctx context.Context, repo, image string, launch *box.CapturedEgress, script string) (stdout string, err error)
}

// newToolBox is the test seam: the real runtime outside this package's tests.
var newToolBox = func(a *app) toolBox { return &runtimeToolBox{a: a} }

type runtimeToolBox struct {
	a  *app
	rt runtime.Runtime
}

func (b *runtimeToolBox) ready(ctx context.Context) error {
	rt := b.a.rt
	if !b.a.rtSet {
		var err error
		if rt, err = runtime.DetectContext(ctx, b.a.cfg.RuntimeName); err != nil {
			return err
		}
	}
	if err := rt.EnsureDaemonContext(ctx); err != nil {
		return errors.New(runtimeTitle(rt.Name) + " is not running")
	}
	b.rt = rt
	return nil
}

func (b *runtimeToolBox) imageID(ctx context.Context, image string) (string, bool) {
	id := b.rt.ImageIDContext(ctx, image)
	return id, id != "" || box.ImageExists(b.rt, image)
}

func (b *runtimeToolBox) filteredImage(ctx context.Context, repo string) (string, error) {
	return box.FilteredImageName(ctx, b.rt, repo)
}

// isolate admits the box as a filtered run of the project, with nothing it may reach: no rule, no
// agent or account, and none of the project's box.ssh, box.secrets or uses:. It never sets the host
// up or builds the project's image.
func (b *runtimeToolBox) isolate(ctx context.Context, repo string) (*box.CapturedEgress, string, string, error) {
	launch, err := box.AdmitNoDestinations(b.a.cfg.Clone(), b.rt, toolSpec(ctx, repo))
	if err != nil {
		return nil, "", "", err
	}
	name, id, err := box.FilteredImage(ctx, b.rt, launch)
	if err != nil {
		_ = launch.Close()
		return nil, "", "", err
	}
	return launch, name, id, nil
}

// A version check needs the project's tool selection files. The selected
// command can be project code, so give both launch paths a read-only bind.
func toolSpec(ctx context.Context, repo string) box.RunSpec {
	return box.RunSpec{Repo: repo, RepoReadOnly: true, Cmd: []string{"sh", toolCheckScript}, Batch: true, Quiet: true, Ctx: ctx}
}

// run starts the box. The offline one is what coop run --egress offline starts for a raw command,
// with the same homes. The filtered one runs exactly the image isolate named, behind the gateway it
// admitted, and mounts no agent home. Both have the same cache, and neither joins a services network,
// so the check starts no service.
func (b *runtimeToolBox) run(ctx context.Context, repo, image string, launch *box.CapturedEgress, script string) (string, error) {
	file, cleanup, err := writeProbeFile(script)
	if err != nil {
		return "", err
	}
	defer cleanup()
	cfg := b.a.cfg.Clone()
	var out, errOut bytes.Buffer
	spec := toolSpec(ctx, repo)
	spec.Cache, spec.Stdout, spec.Stderr = cfg.Cache, &out, &errOut
	spec.ExtraArgs = []string{"-v", file + ":" + toolCheckScript + ":ro"}
	if launch == nil {
		cfg.SetEgress(string(egress.None))
		spec.Image, spec.Homes = image, cfg.Homes
	} else {
		cfg.SetEgress(string(egress.Filtered))
		spec.CapturedEgress, spec.ExpectedImageID = launch, image
	}
	_, err = (&app{cfg: cfg, rt: b.rt, rtSet: true, started: b.a.started}).runBox(spec)
	if err == nil && out.Len() == 0 && errOut.Len() > 0 {
		err = errors.New(strings.TrimSpace(errOut.String()))
	}
	return out.String(), err
}

// toolScript is the program the box runs: one line per probe, each under a time limit, each
// answering "RESULT <language> <exit status> <first line>". mix prints the Erlang it runs on before its
// own version, so that line is skipped. The words come from Coop's own table
// and are quoted, so the script holds nothing a project wrote.
func toolScript(probes []scaffold.ToolProbe) string {
	var b strings.Builder
	fmt.Fprintf(&b, `#!/bin/sh
limit=""
command -v timeout >/dev/null 2>&1 && limit="timeout -k 2 %d"
probe() {
  id=$1; shift
  out=$($limit "$@" 2>&1 </dev/null); code=$?
  line=$(printf '%%s\n' "$out" | grep -v '^Erlang/OTP ' | grep -m1 . | cut -c1-%d)
  printf 'RESULT %%s %%s %%s\n' "$id" "$code" "$line"
}
`, int(toolCommandLimit.Seconds()), toolOutputLimit)
	for _, p := range probes {
		b.WriteString("probe '" + p.Lang + "'")
		for _, word := range p.Argv {
			b.WriteString(" '" + word + "'")
		}
		b.WriteString("\n")
	}
	return b.String()
}

type toolResult struct {
	code int
	line string
}

// parseToolResults reads the script's RESULT lines, the first one per language.
func parseToolResults(stdout string) map[string]toolResult {
	out := map[string]toolResult{}
	for _, line := range strings.Split(stdout, "\n") {
		f := strings.SplitN(strings.TrimRight(line, "\r"), " ", 4)
		if len(f) < 3 || f[0] != "RESULT" {
			continue
		}
		code, err := strconv.Atoi(f[2])
		if _, seen := out[f[1]]; seen || err != nil {
			continue
		}
		r := toolResult{code: code}
		if len(f) == 4 {
			r.line = toolLine(f[3])
		}
		out[f[1]] = r
	}
	return out
}

// toolLine keeps the printable part of a line a box printed, up to toolOutputLimit characters.
func toolLine(line string) string {
	clean := strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(line, "")))
	if r := []rune(clean); len(r) > toolOutputLimit {
		clean = string(r[:toolOutputLimit])
	}
	return clean
}

// checkTools runs the check and saves its result. It returns a row for every detected language
// whatever happened: a check that could not run says so in each row.
func (a *app) checkTools(ctx context.Context, repo string, tb toolBox) *toolCheckJSON {
	probes := scaffold.ToolProbes(repo)
	out := &toolCheckJSON{Version: 1, Root: repo, CheckedAt: time.Now().UTC().Format(time.RFC3339), Tools: []toolRowJSON{}}
	for _, p := range probes {
		out.Tools = append(out.Tools, toolRowJSON{Language: p.Lang, Name: p.Name, Command: p.Argv, State: toolUnchecked, Next: []string{}})
	}
	ctx, cancel := context.WithTimeout(ctx, toolCheckLimit)
	defer cancel()
	filtered, accessErr := a.toolNetwork(ctx, repo)
	if !filtered && accessErr == nil {
		out.Image.Name = box.ImageForRepo(repo, a.cfg.BaseImage, a.cfg.ImageOverride)
	}
	if len(probes) == 0 {
		out.OK = true
		return out
	}
	unchecked := func(reason string, next ...string) *toolCheckJSON {
		for i := range out.Tools {
			out.Tools[i].Reason, out.Tools[i].Next = reason, append([]string{}, next...)
		}
		return out
	}
	// Which image the agents run is not known, so none is checked.
	if accessErr != nil {
		return unchecked("co:op cannot read this project's network access: " + sentence(firstLine(accessErr)))
	}
	if err := tb.ready(ctx); err != nil {
		return unchecked(sentence(firstLine(err)))
	}
	image := out.Image.Name
	var launch *box.CapturedEgress
	if filtered {
		// A box that cannot start reaching nothing leaves every row unchecked: no other image is checked.
		var err error
		if launch, out.Image.Name, out.Image.ID, err = tb.isolate(ctx, repo); err != nil {
			reason, next := isolationRefusal(err)
			return unchecked(reason, next...)
		}
		defer launch.Close()
		image = out.Image.Name
	} else {
		id, built := tb.imageID(ctx, image)
		switch {
		case !built && image == a.cfg.ImageOverride:
			return unchecked("Image " + image + " from COOP_IMAGE is not on this host.")
		case !built:
			return unchecked("Image "+image+" is not built.", toolBuild)
		}
		out.Image.ID = id
	}
	id := out.Image.ID
	dockerfile := project.DockerfilePath(repo)
	requirements := scaffold.ToolRequirements(repo, dockerfile, probes)
	runImage := image
	if launch != nil {
		runImage = id // the filtered box runs exactly the image its launch admitted
	}
	stdout, runErr := tb.run(ctx, repo, runImage, launch, toolScript(probes))
	results := parseToolResults(stdout)
	if len(results) == 0 {
		reason := "The box printed no result."
		switch {
		case errors.Is(ctx.Err(), context.DeadlineExceeded):
			reason = toolDeadlineReason()
		case runErr != nil:
			reason = "The box did not start: " + sentence(firstLine(runErr))
		}
		return unchecked(reason)
	}
	// A result shown immediately must meet the same freshness check as a
	// saved result. Never offer a repair for a different image or tool set.
	if !a.sameToolImage(ctx, repo, tb, image, id) ||
		requirements != scaffold.ToolRequirements(repo, project.DockerfilePath(repo), scaffold.ToolProbes(repo)) {
		return unchecked("The project requirements or sandbox image changed or could not be verified. Check again.")
	}
	advice := a.toolAdvice(repo, dockerfile, toolBuild)
	out.OK = true
	for i := range out.Tools {
		row := &out.Tools[i]
		r, ran := results[row.Language]
		switch {
		case !ran && errors.Is(ctx.Err(), context.DeadlineExceeded):
			row.Reason = toolDeadlineReason()
		case !ran:
			row.Reason = "The box stopped before this command ran."
		case r.code == 0:
			row.State, row.Output = toolFound, r.line
		case r.code == 127:
			row.State = toolMissing
			advice.fill(row)
		case r.code == 124 || r.code == 137 || r.code == 143:
			row.State, row.Output = toolFailed, r.line
			row.Reason = fmt.Sprintf("No answer within %d seconds.", int(toolCommandLimit.Seconds()))
		case strings.HasPrefix(r.line, "No version is set for command") && !advice.override:
			// asdf's shim: .tool-versions names a version this image was not built with.
			row.State, row.Output = toolFailed, r.line
			row.Reason, row.Next = "The image was built before .tool-versions named this version.", []string{toolBuild}
		default:
			row.State, row.Output = toolFailed, r.line
			row.Reason = fmt.Sprintf("Exit status %d.", r.code)
		}
		out.OK = out.OK && row.State == toolFound
	}
	if err := saveToolCheck(repo, savedToolCheck{Image: image, ImageID: id, Requirements: requirements, Result: out}); err != nil {
		ui.Warning("Could not save the tool check", sentence(firstLine(err)), "coop init --plan --json will not show this result.")
	}
	return out
}

func toolDeadlineReason() string {
	return fmt.Sprintf("The check stopped after %d minutes.", int(toolCheckLimit.Minutes()))
}

// isolationRefusal is why a filtered box that reaches nothing did not start, and the command that
// fixes it where there is one. The check never sets the host up or builds the image itself.
func isolationRefusal(err error) (string, []string) {
	var required *box.ProjectBuildRequired
	var notBuilt *box.FilteredImageNotBuilt
	switch {
	case errors.Is(err, box.ErrNetworkSetupRequired):
		return "This host is not set up for filtered runs.", []string{"coop net setup"}
	case errors.As(err, &required) && required.Refused:
		return "co:op refused the last build of this project's box: " + sentence(firstLine(errors.New(required.Reason))), nil
	case errors.As(err, &required):
		return "This project's filtered box is not built: " + sentence(firstLine(errors.New(required.Reason))), []string{toolBuild}
	case errors.As(err, &notBuilt):
		return "This project's filtered box is not built.", []string{toolBuild}
	}
	return "The filtered box cannot start with no network access: " + sentence(firstLine(err)), nil
}

// toolBuild builds the image the check runs. A plain coop build builds the image of the project's own
// network mode, as the check picks it.
const toolBuild = "coop build"

// toolNetwork reports whether the project's agents run filtered, decided as a launch decides it: the
// remembered approval, COOP_EGRESS, the project's box.egress, then the built-in default, which is
// filtered for a project that is not set up too.
func (a *app) toolNetwork(ctx context.Context, repo string) (bool, error) {
	access, err := box.ProjectNetworkAccess(ctx, a.cfg, repo)
	if err != nil {
		return false, err
	}
	return access.Mode == egress.Filtered, nil
}

// toolAdvice is what a missing tool's row says to do, worked out once for the project.
type toolAdvice struct {
	unterminated bool
	override     bool                // COOP_IMAGE names the image, which Coop does not build
	dockerfile   string              // the box Dockerfile's path in the project
	ownsImage    bool                // the project wrote or edited that file, and decides its tools there
	lacks        string              // why setup's own Dockerfile has to be written again for the pins, or ""
	toolVersions bool                // the project has a .tool-versions
	pins         map[string][]string // by language name, the lines that add a toolchain .tool-versions lacks
	edits        map[string]string   // by language name, the change to a line that installs nothing in the box
	pinnable     bool                // every such line names its version, so --pin-tools can write them
	rebuild      []string            // the commands that build the box from .tool-versions
	build        string
}

func (a *app) toolAdvice(repo, dockerfile, build string) toolAdvice {
	// The recipe an earlier co:op wrote is not the project's own: an edit would only keep it from being
	// written again.
	outdated := scaffold.DockerfileOutdated(repo)
	advice := toolAdvice{
		override: a.cfg.ImageOverride != "", dockerfile: filepath.ToSlash(dockerfile), build: build,
		ownsImage:    projectOwnsDockerfile(repo) && !outdated,
		toolVersions: fileExists(filepath.Join(repo, ".tool-versions")),
		pins:         map[string][]string{}, edits: map[string]string{}, pinnable: true,
	}
	var all []string
	for _, tc := range scaffold.Toolchains(repo, scaffold.DetectStacks(repo)) {
		advice.unterminated = tc.Unterminated
		all = append(all, tc.Pins...)
		// The Java version and the build tool each have their own probe.
		// Give each missing row just its own pin, never two append commands
		// for the same tool.
		for _, pin := range tc.Pins {
			name := tc.Name
			if tc.Name == "Java" {
				switch {
				case strings.HasPrefix(pin, "maven "):
					name = "Maven"
				case strings.HasPrefix(pin, "gradle "):
					name = "Gradle"
				}
			}
			if len(tc.Lines) > 0 {
				advice.edits[name], advice.pinnable = "In .tool-versions, "+replaceLine(tc, quoted)+".", false
				continue
			}
			advice.pins[name] = append(advice.pins[name], pin)
			advice.pinnable = advice.pinnable && !strings.Contains(pin, "<version>")
		}
	}
	advice.rebuild = []string{"coop init --stack asdf", build}
	if fileExists(filepath.Join(repo, dockerfile)) {
		// Setup keeps the Dockerfile it wrote before: one an earlier co:op wrote, or that lacks what a
		// tool builds with, goes first, and any other needs only the build.
		if lacks := scaffold.DockerfileLacks(repo, all); outdated || len(lacks) > 0 {
			advice.lacks, advice.pinnable = "An earlier co:op wrote "+project.DefaultDockerfile+".", false
			if !outdated {
				advice.lacks = dockerfileLacks(lacks)
			}
			advice.rebuild = append([]string{"rm " + project.DefaultDockerfile}, advice.rebuild...)
		} else {
			advice.rebuild = []string{build}
		}
	}
	return advice
}

// fill gives a missing row its next steps. Where .tool-versions decides the box's tools, they are
// the lines to add and the commands that build the box from them, setup's own Dockerfile included; where
// the project has its own, or the language has no asdf plugin Coop names, the tool goes into that file.
func (v toolAdvice) fill(row *toolRowJSON) {
	pins := v.pins[row.Name]
	switch {
	case v.override:
		row.Reason = "COOP_IMAGE names this image, and co:op does not build it."
	case v.ownsImage:
		row.Dockerfile, row.Next = v.dockerfile, []string{v.build}
	case v.edits[row.Name] != "":
		row.Reason, row.Next = strings.TrimSpace(v.edits[row.Name]+" "+v.lacks), v.rebuild
	case len(pins) > 0:
		row.Pins, row.Reason = pins, v.lacks
		if v.pinnable {
			row.Option = "--pin-tools"
		}
		// A line whose version the project names is a command; one with "<version>" is for the
		// person to complete, so it stays a fact in Pins.
		for _, pin := range pins {
			if !strings.Contains(pin, "<version>") {
				row.Next = append(row.Next, pinCommand(pin, v.unterminated && len(row.Next) == 0))
			}
		}
		row.Next = append(row.Next, v.rebuild...)
	case v.toolVersions:
		// Already pinned, and this image was built without it.
		row.Reason, row.Next = v.lacks, v.rebuild
	default:
		row.Dockerfile, row.Next = v.dockerfile, []string{v.build}
	}
}

// savedToolCheck is the last result with what it was checked against.
type savedToolCheck struct {
	Image        string         `json:"image"`
	ImageID      string         `json:"image_id"`
	Requirements string         `json:"requirements"`
	Result       *toolCheckJSON `json:"result"`
}

func saveToolCheck(repo string, saved savedToolCheck) error {
	data, err := json.MarshalIndent(saved, "", "  ")
	if err != nil {
		return err
	}
	root, err := forkspace.OpenStateRoot(repo, toolCheckFolder, true)
	if err != nil {
		return err
	}
	defer root.Close()
	return writeToolCheck(root, append(data, '\n'))
}

// writeToolCheck replaces the record through the opened folder, so it lands there even if another folder
// or a link has the folder's name by now. The folder is not synced: a check that a power loss undoes is
// run again.
func writeToolCheck(root *os.Root, data []byte) error {
	f, tmp, err := forkspace.CreateTempIn(root, "."+toolCheckFile+"-")
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err == nil {
		err = root.Rename(tmp, toolCheckFile)
	}
	if err != nil {
		_ = root.Remove(tmp)
	}
	return err
}

// currentToolCheck returns the saved result while it still describes this project's box: the same
// .tool-versions, box Dockerfile and detected languages, the same image name (the filtered image's
// for a project whose network access is filtered) and the same image behind that name. Anything
// else, a runtime that does not answer included, returns nil, so a result never carries over to
// another image or other requirements.
func (a *app) currentToolCheck(repo string) *toolCheckJSON {
	root, err := forkspace.OpenStateRoot(repo, toolCheckFolder, false)
	if err != nil {
		return nil
	}
	defer root.Close()
	data, err := root.ReadFile(toolCheckFile)
	if err != nil {
		return nil
	}
	var saved savedToolCheck
	if json.Unmarshal(data, &saved) != nil || saved.Result == nil || saved.Result.Version != 1 || saved.ImageID == "" {
		return nil
	}
	if saved.Requirements != scaffold.ToolRequirements(repo, project.DockerfilePath(repo), scaffold.ToolProbes(repo)) {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	tb := newToolBox(a)
	if tb.ready(ctx) != nil {
		return nil
	}
	if !a.sameToolImage(ctx, repo, tb, saved.Image, saved.ImageID) {
		return nil
	}
	return saved.Result
}

func (a *app) sameToolImage(ctx context.Context, repo string, tb toolBox, name, id string) bool {
	image := box.ImageForRepo(repo, a.cfg.BaseImage, a.cfg.ImageOverride)
	filtered, err := a.toolNetwork(ctx, repo)
	if err != nil {
		return false
	}
	if filtered {
		if image, err = tb.filteredImage(ctx, repo); err != nil {
			return false
		}
	}
	if image != name || id == "" {
		return false
	}
	current, ok := tb.imageID(ctx, image)
	return ok && current == id
}

// cmdInitCheckTools is coop init --check-tools [--json]. It exits 0 when every tool was found and 1
// otherwise, so a script can use it.
func (a *app) cmdInitCheckTools(args []string) (int, error) {
	asJSON := false
	for _, arg := range args {
		switch arg {
		case "--check-tools":
		case "--json":
			asJSON = true
		default:
			return 2, &ui.UsageError{
				Headline: "--check-tools takes only --json",
				Rows:     [][2]string{{"Fix:", "Remove " + arg + "."}, {"Example:", "coop init --check-tools --json"}, {"Help:", ui.HelpCommand("coop init")}},
			}
		}
	}
	repo, _, err := loadProject(a.cfg.RepoOverride)
	if err != nil {
		return -1, err
	}
	// The check starts a box, so it refuses the folders every box command refuses.
	if err := box.CheckCoopFolders(a.cfg, repo); err != nil {
		return -1, err
	}
	var result *toolCheckJSON
	if stopped, _ := box.UntilInterrupted(func(ctx context.Context) error {
		result = a.checkTools(ctx, repo, newToolBox(a))
		return nil
	}); stopped != 0 {
		return stopped, nil
	}
	if asJSON {
		if err := printInitJSON(result); err != nil {
			return 1, err
		}
	} else {
		printToolCheck(result)
	}
	if !result.OK {
		return 1, nil
	}
	return 0, nil
}

// printToolCheck prints the rows: each tool, its state and what the command printed, then the
// commands a missing tool needs. A box printed the output and can name the files, so both are
// shown escaped.
func printToolCheck(result *toolCheckJSON) {
	ui.Note("%s", ui.Bold("Tools in this project's box"))
	image := result.Image.Name
	if image == "" {
		image = "none"
	}
	ui.Note("  Image: %s", ui.SafeInline(image))
	if len(result.Tools) == 0 {
		ui.Note("  Tools: none detected")
		return
	}
	width := 0
	for _, row := range result.Tools {
		width = max(width, len(row.Name))
	}
	ui.Note("")
	for _, row := range result.Tools {
		command := strings.Join(row.Command, " ")
		detail := row.Output
		switch row.State {
		case toolMissing:
			detail = command
			if row.Reason != "" {
				detail += ": " + row.Reason
			}
		case toolFailed:
			detail = command + ": " + row.Reason
			if row.Output != "" {
				detail += " " + row.Output
			}
		case toolUnchecked:
			detail = row.Reason
		}
		ui.Note("  %-*s  %-9s  %s", width, row.Name, row.State, ui.SafeInline(detail))
		for _, pin := range row.Pins {
			if strings.Contains(pin, "<version>") {
				ui.Note("    Add to .tool-versions: %s", ui.SafeInline(pin))
			}
		}
		if row.Dockerfile != "" {
			ui.Note("    Add to the box Dockerfile: %s", ui.SafeInline(row.Dockerfile))
		}
		for _, next := range row.Next {
			ui.Note("    %s %s", ui.Cyan("→"), ui.SafeInline(next))
		}
	}
}
