package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/loop"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/scaffold"
	"github.com/AndrewDryga/coop/internal/ui"
)

// `coop init --plan --json` shows what setting a project up would change, and
// `coop init --apply <digest> --json` makes exactly those changes. They are for a program that
// shows the changes to a person first: the desktop app, or an agent helping with setup.
//
// The plan runs the same setup code as `coop init` on a copy of what setup reads (see
// scaffold.Mirror), so it writes nothing to the project and runs nothing from it. The digest
// covers the folder, the choices and every planned change with the state each file is in now.
// Apply works the plan out again and refuses when the digest differs, so a project that changed
// after the person looked gets a fresh preview and never an unseen change.

// initChoices is everything a person chose, or Coop detected for them, before setup writes.
type initChoices struct {
	deferHooks bool // verify a reviewed apply before activating its Git hooks
	stack      string
	langs      []string
	agentDirs  []string
	services   []string
	gitInit    bool
	// pinTools asks setup to pin the toolchains the box lacks; pins are the lines it adds to
	// .tool-versions, worked out from the project and never from the mirror.
	pinTools bool
	pins     []string
	// instructions is the section --add-instructions appends to the project's own AGENTS.md,
	// worked out from the project and shown to the person before anything is written.
	instructions    scaffold.InstructionsProposal
	addInstructions bool
}

// initDone is what setup wrote that its report names.
type initDone struct {
	notices                  []scaffold.Notice
	folders                  scaffold.Folders
	registered, unregistered []string
}

// scaffoldProject makes every change `coop init` makes inside the project folder.
func (a *app) scaffoldProject(repo string, c initChoices) (initDone, error) {
	var done initDone
	// First, so a file that changed since the person saw the addition stops setup before it writes.
	if err := scaffold.AddInstructions(repo, c.instructions); err != nil {
		return done, err
	}
	if len(c.pins) > 0 {
		if err := scaffold.PinTools(repo, c.pins); err != nil {
			return done, err
		}
	}
	// Every write below keeps a file that is there, so a project already set up gets its new
	// services as `coop init --services` adds them: by an edit of the files it has.
	services, added := c.services, []string(nil)
	if scaffold.Initialized(repo) {
		services, added = nil, c.services
	}
	write := scaffold.Init
	if c.deferHooks {
		write = scaffold.InitFiles
	}
	notices, err := write(repo, c.stack, c.langs, c.agentDirs, services...)
	done.notices = notices
	if err != nil {
		return done, err
	}
	if err := scaffold.WriteCompose(repo, services); err != nil {
		return done, err
	}
	if len(added) > 0 {
		notices, err := addProjectServices(repo, added)
		done.notices = append(done.notices, notices...)
		if err != nil {
			return done, err
		}
	}
	// Monorepo: Init already wrote the root .agent/project.yaml with the members it found (never
	// clobbering one); give each member its task queue and register any the file lacks.
	folders, err := scaffold.SurveyFolders(repo)
	if err != nil {
		return done, err
	}
	done.folders = folders
	for _, s := range folders.Subprojects {
		// Members get only the minimal set — their own task queue (plus a backlog drawer on demand)
		// — since they share the root's AGENTS.md, skills, rules, hooks, box, and its single
		// top-level project.yaml. A member never gets a project.yaml of its own.
		if err := scaffold.InitSubproject(repo, filepath.Join(repo, filepath.FromSlash(s))); err != nil {
			return done, err
		}
	}
	if len(folders.Subprojects) > 0 {
		// A re-init keeps an existing project.yaml, so register newly-added members in it: an
		// unlisted member is a queue coop silently ignores, which is never what you wanted when you
		// created it.
		done.registered, err = scaffold.RegisterSubprojects(repo, folders.Subprojects)
		if err != nil {
			return done, err
		}
		// Only if the edit couldn't be placed (a hand-restructured project.yaml) does the advisory
		// remain — coop never silently drops a member on the floor.
		if pj, err := project.Load(repo); err == nil {
			for _, s := range folders.Subprojects {
				if !slices.Contains(pj.Subprojects, s) {
					done.unregistered = append(done.unregistered, s)
				}
			}
		}
	}
	return done, nil
}

// addProjectServices adds services and the network rules they need to a project already set up.
// A rule project.yaml has no safe place for comes back as a notice with its text.
func addProjectServices(repo string, services []string) ([]scaffold.Notice, error) {
	p, err := project.Load(repo)
	if err != nil {
		return nil, err
	}
	added, err := scaffold.AddComposeServices(repo, p.ComposeRel(), services)
	if err != nil {
		return nil, err
	}
	rules, err := scaffold.AddServiceRules(repo, slices.Concat(added.Added, added.Existing))
	if err != nil || len(rules.Unplaced) == 0 {
		return nil, err
	}
	var text strings.Builder
	for _, rule := range rules.Unplaced {
		text.WriteString("\n" + strings.TrimRight(netRuleYAML(serviceEgressRule(rule)), "\n"))
	}
	return []scaffold.Notice{{
		Headline: countWord(len(rules.Unplaced), "network rule") + " still to add",
		Reason:   project.File + " uses an egress_rules layout co:op could not update safely.",
		Action:   "Add this under box.egress_rules, then run coop approve:" + text.String(),
	}}, nil
}

// initPreview is the --plan, --apply and --check request.
type initPreview struct {
	fresh         bool
	request       string
	notices       []initNoticeJSON
	plan          bool
	readiness     bool
	apply         string
	commitChanges bool
	sign          bool
	// commit is --commit, and commitDigest the digest that may follow it.
	commit       bool
	commitDigest string
	json         bool
	gitInit      bool
	pinTools     bool
	// addInstructions is --add-instructions, which a plain coop init takes too.
	addInstructions bool
	// toolVersions is --tool-versions, which scopes --commit to the project's own .tool-versions.
	toolVersions bool
}

func (p initPreview) active() bool { return p.plan || p.readiness || p.apply != "" }

// check refuses options that do not go together. choices is whether --stack, --agents or
// --services was passed.
func (p initPreview) check(servicesChooser, choices bool) error {
	usage := func(headline, fix string) error {
		return &ui.UsageError{Headline: headline, Rows: [][2]string{{"Fix:", fix}, {"Preview setup:", "coop init --plan --json"}}}
	}
	switch {
	case p.sign && !p.commit && !p.commitChanges:
		return usage("--sign needs --commit or --commit-changes", "Choose which setup files to commit.")
	case p.commitChanges && p.apply == "":
		return usage("--commit-changes works only with --apply", "Review the plan and apply it by its digest.")
	case p.toolVersions && !p.commit:
		return &ui.UsageError{Headline: "--tool-versions works only with --commit", Rows: [][2]string{{"Fix:", "Add --commit, or remove the option."}, {"Example:", "coop init --commit --tool-versions"}}}
	case p.commit && p.active():
		return usage("--plan, --apply, --check and --commit cannot be used together", "Use one of them.")
	case p.commit && (p.gitInit || p.pinTools || p.addInstructions || choices):
		return &ui.UsageError{Headline: "--commit takes only a digest, --tool-versions, --sign and --json", Rows: [][2]string{{"Fix:", "Remove the other options."}, {"Example:", "coop init --commit"}}}
	case p.commit:
		return nil
	case !p.active() && (p.json || p.gitInit || p.pinTools):
		return usage("--json, --git-init and --pin-tools work only with --plan or --apply", "Add --plan, or remove the option.")
	case !p.active():
		return nil
	case (p.plan && p.apply != "") || (p.readiness && (p.plan || p.apply != "")):
		return usage("--plan, --apply and --check cannot be used together", "Use one of them.")
	case p.readiness && (p.gitInit || p.pinTools):
		return usage("--git-init and --pin-tools work only with --plan or --apply", "Remove the option.")
	case p.readiness && p.addInstructions:
		return usage("--add-instructions cannot be used with --check", "Remove the option.")
	case !p.json:
		return usage("--plan, --apply and --check print JSON", "Add --json.")
	case servicesChooser:
		return usage("--services needs a list with --plan or --apply", "Name the services, for example --services postgres.")
	}
	return nil
}

// initPlanJSON is coop init --plan --json.
type initPlanJSON struct {
	heldHooks  *initNoticeJSON
	SetupBuild string `json:"setup_build,omitempty"`
	BuildTools string `json:"build_tools,omitempty"`
	// pins are the .tool-versions lines applying adds, set when --pin-tools said yes.
	pins []string
	// boxCopiesToolVersions is whether the box Dockerfile, as setup leaves it, copies
	// .tool-versions into the image.
	boxCopiesToolVersions bool
	// setupFiles are the paths setup can write in this project, worked out from the plan's
	// mirror when the project can have setup files that are not committed.
	setupFiles []string
	// instructions is the addition to AGENTS.md applying makes, set when --add-instructions said yes.
	instructions scaffold.InstructionsProposal
	Version      int    `json:"version"`
	Root         string `json:"root"`
	// Initialized is a project Coop already set up: the changes add only what is missing.
	Initialized bool `json:"initialized"`
	// Ready is false while a question is open; then there are no changes to apply.
	Ready     bool               `json:"ready"`
	Git       initPlanGitJSON    `json:"git"`
	Detected  initDetectedJSON   `json:"detected"`
	Choices   initChoicesJSON    `json:"choices"`
	Questions []initQuestionJSON `json:"questions"`
	Notices   []initNoticeJSON   `json:"notices"`
	Changes   []initChangeJSON   `json:"changes"`
	// Effects are changes outside the project's files.
	Effects []initEffectJSON `json:"effects"`
	Digest  string           `json:"digest"`
	// Fork names the checkout when the folder is one of its coop forks. Its agent writes the
	// fork's .git/config, so no Git command meant for the person's checkout belongs there.
	Fork *initForkJSON `json:"fork,omitempty"`
	// ToolCheck is the last coop init --check-tools result, present only while the image and the
	// project's requirements are the ones it was checked against. The digest does not cover it.
	ToolCheck *toolCheckJSON `json:"tool_check,omitempty"`
}

type initForkJSON struct {
	Name     string `json:"name"`
	Checkout string `json:"checkout"`
}

type initPlanGitJSON struct {
	Repository bool `json:"repository"`
	// Init is true when applying creates the repository, which only --git-init asks for.
	Init bool `json:"init"`
	// HistoryUnreadable is true in a shallow clone whose history Coop cannot read to check an
	// attempt: setup works there, and no loop or fork loop starts until git fetch --unshallow.
	HistoryUnreadable bool `json:"history_unreadable"`
	// Uncommitted are the files setup manages that exist and are untracked or differ from the
	// last commit, which is where a fork starts. UncommittedDigest names them with what they
	// hold now, for coop init --commit, and is empty when there are none. Neither is part of
	// the plan's digest.
	Uncommitted       []string `json:"uncommitted"`
	UncommittedDigest string   `json:"uncommitted_digest"`
	// ToolVersions is the project's own .tool-versions while a notice says a fork's box needs it
	// committed, for coop init --commit <digest> --tool-versions. It is not part of the digest.
	ToolVersions *initToolVersionsJSON `json:"tool_versions,omitempty"`
}

type initDetectedJSON struct {
	Stacks []string `json:"stacks"`
	// Languages are every language setup recognized, to tell the person what it found: the
	// stacks, then the ones Coop writes no commit check for.
	Languages    []string `json:"languages"`
	ToolVersions bool     `json:"tool_versions"`
	Subprojects  []string `json:"subprojects"`
	// Toolchains are the languages the project uses that its box cannot build yet.
	Toolchains []initToolchainJSON `json:"toolchains"`
	Dockerfile string              `json:"dockerfile,omitempty"`
	Compose    string              `json:"compose,omitempty"`
	// Guidance are the project's own instructions for agents and contributors, and CI its CI workflow
	// files, at most 100 of each. Setup writes nothing for them: they are for the setup agent to read
	// and propose context.routes and a gate from.
	Guidance []string `json:"guidance"`
	CI       []string `json:"ci"`
}

// docs lists the guidance and CI files of the project, or the mirror of it, in dir.
func (d *initDetectedJSON) docs(dir string) {
	guidance, ci := scaffold.ProjectDocs(dir)
	d.Guidance, d.CI = orEmpty(guidance), orEmpty(ci)
}

type initToolchainJSON struct {
	Name string `json:"name"`
	// Pins are the .tool-versions lines that add it; "<version>" stands where the project
	// names no version.
	Pins []string `json:"pins"`
	// Source is where a Go version comes from: go_directive, the oldest release the module
	// supports, or toolchain_directive, the release go.mod chose to build with.
	Source string `json:"source,omitempty"`
	// Major is the Java major version the build files declare, such as "17", and MajorFiles are
	// the files that declare one. It is not a pin: the distribution and patch release are the
	// person's to choose. With MajorFiles and no Major, the declarations differ or are computed.
	Major      string   `json:"major,omitempty"`
	MajorFiles []string `json:"major_files,omitempty"`
}

type initChoicesJSON struct {
	Agents   initChoiceJSON `json:"agents"`
	Services initChoiceJSON `json:"services"`
	Stack    string         `json:"stack,omitempty"`
	// Instructions is present when the project's own AGENTS.md lacks Coop's instructions, or
	// holds the section another Coop version added.
	Instructions *initInstructionsJSON `json:"instructions,omitempty"`
}

// initInstructionsJSON is the choice to add Coop's instructions to the project's own AGENTS.md.
// Nothing is added unless Option is passed. Then the AGENTS.md entry in changes holds the file
// before and after, and the digest covers both.
type initInstructionsJSON struct {
	Path string `json:"path"`
	// Available is true when Coop can add Text to the end of the file, or put it in place of
	// Replaces. When it is false, Reason says why Coop will not edit the file, and Text is for
	// the person to add by hand.
	Available bool `json:"available"`
	// Selected is true when Option was passed.
	Selected bool `json:"selected"`
	// Option is what to add to the command to choose the addition.
	Option string `json:"option"`
	Reason string `json:"reason,omitempty"`
	// Text is the delimited section, exactly as it is appended after the project's own text.
	Text string `json:"text"`
	// Replaces is set when the file holds the section another Coop version added and nobody
	// edited since: that section, without its last line end, which Option replaces with Text
	// instead of appending.
	Replaces string `json:"replaces,omitempty"`
}

type initChoiceJSON struct {
	Available []string `json:"available"`
	Selected  []string `json:"selected"`
}

type initQuestionJSON struct {
	ID       string `json:"id"`
	Headline string `json:"headline"`
	Detail   string `json:"detail"`
	// Option is what to add to the command to answer yes.
	Option string `json:"option"`
}

type initNoticeJSON struct {
	Headline string `json:"headline"`
	Reason   string `json:"reason"`
	Action   string `json:"action"`
}

type initChangeJSON struct {
	Path string `json:"path"`
	// Action is create or change. Kind is file, link or folder.
	Action string `json:"action"`
	Kind   string `json:"kind"`
	Mode   string `json:"mode,omitempty"`
	Target string `json:"target,omitempty"`
	// BeforeSum and AfterSum are SHA-256 of a file's bytes.
	BeforeSum string `json:"before_sha256,omitempty"`
	AfterSum  string `json:"after_sha256,omitempty"`
	// Before and After are a file's text when it is short and valid UTF-8.
	Before *string `json:"before,omitempty"`
	After  *string `json:"after,omitempty"`
}

type initEffectJSON struct {
	Hooks *scaffold.HookActivation `json:"hooks,omitempty"`
	// Kind is git_init, git_config, git_hook or settings_file.
	Kind   string `json:"kind"`
	Detail string `json:"detail"`
}

// initApplyJSON is coop init --apply <digest> --json.
type initApplyJSON struct {
	Version     int    `json:"version"`
	Applied     bool   `json:"applied"`
	Committed   string `json:"committed,omitempty"`
	CommitError string `json:"commit_error,omitempty"`
	// Stale is true when the project or the choices changed since the digest was made. Plan
	// then holds the new preview to show.
	Stale bool          `json:"stale"`
	Plan  *initPlanJSON `json:"plan,omitempty"`
	// Differences are paths that do not hold what the plan said after applying it.
	Differences []string         `json:"differences"`
	Notices     []initNoticeJSON `json:"notices"`
	// Uncommitted and UncommittedDigest are the plan's git.uncommitted and
	// git.uncommitted_digest once the changes are made. Commit is the command that commits those
	// files, present when there are any.
	Uncommitted       []string `json:"uncommitted"`
	UncommittedDigest string   `json:"uncommitted_digest"`
	Commit            []string `json:"commit,omitempty"`
}

// initCheckJSON is coop init --check --json: what this Mac still needs before an agent can run
// in the project. It reads state and changes nothing. Accounts are in coop credentials --json.
type initCheckJSON struct {
	Version int              `json:"version"`
	Root    string           `json:"root"`
	Git     initCheckGitJSON `json:"git"`
	Runtime initCheckRunJSON `json:"runtime"`
	Image   initCheckImgJSON `json:"image"`
}

type initCheckGitJSON struct {
	Installed  bool `json:"installed"`
	Repository bool `json:"repository"`
}

type initCheckRunJSON struct {
	Target string `json:"target,omitempty"`
	// Name is docker or container, or "" when none is installed.
	Name string `json:"name"`
	// State is ready, stopped (installed, and its daemon does not answer) or missing.
	State  string `json:"state"`
	Detail string `json:"detail,omitempty"`
	// Filters is whether this runtime can run a project with filtered networking.
	Filters bool `json:"filters"`
}

type initCheckImgJSON struct {
	// Network is the project's network mode: filtered, open or offline. A project that is not
	// set up yet gets the mode setup gives it, filtered.
	Network string `json:"network"`
	// Prepare is the command that builds what the first run needs, so that run starts at once.
	// A first run prepares it too, and takes that much longer.
	Prepare []string `json:"prepare"`
	Name    string   `json:"name,omitempty"`
	// Built is whether the runtime holds the image an open or offline project's boxes start
	// from. For a filtered project with a box Dockerfile it is whether a run would start without
	// `coop build`. An approved image that still needs rebuilding uses --approved-only. It is absent for a filtered project with no Dockerfile, whose images Coop checks
	// when a run starts, when that could not be asked, and while the runtime is not ready.
	Built *bool `json:"built,omitempty"`
	// Rebuild is whether the next run builds the project's box image before it starts: the
	// runtime lacks it, or it was built from an earlier box definition. That build can take many
	// minutes. Absent while the runtime is not ready.
	Rebuild      *bool `json:"rebuild,omitempty"`
	NetworkReady *bool `json:"network_ready,omitempty"`
}

// gitInstalled is whether a Git that runs is on the PATH. On a Mac, /usr/bin/git is there
// without Apple's developer tools: it is a stand-in that asks to install them when run. So
// that path counts only when the tools are installed, and it is never run to find out.
func gitInstalled(look func(string) (string, error), tools func() bool) bool {
	path, err := look("git")
	if err != nil {
		return false
	}
	return path != "/usr/bin/git" || tools()
}

// appleDeveloperTools is whether the Mac has the tools /usr/bin/git stands in for. Anywhere
// but a Mac, /usr/bin/git is Git itself.
func appleDeveloperTools() bool {
	if _, err := os.Stat("/usr/bin/xcode-select"); err != nil {
		return true
	}
	return exec.Command("/usr/bin/xcode-select", "-p").Run() == nil
}

// setupTarget reuses the daemon probe for readiness. A runtime without
// an identifiable build destination may still be used for manual setup.
func setupTarget(ctx context.Context, rt runtime.Runtime) (string, error) {
	if rt.IsApple() {
		if err := rt.EnsureDaemonContext(ctx); err != nil {
			return "", err
		}
	} else {
		id, err := rt.DaemonID(ctx)
		if err != nil || id == "" {
			return "", err
		}
		return fmt.Sprintf("%x", sha256.Sum256([]byte(rt.Name+"\x00"+id))), nil
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(rt.Name))), nil
}

func (a *app) initCheck(repo string) (int, error) {
	out := initCheckJSON{Version: 1, Root: repo}
	out.Git.Installed = gitInstalled(exec.LookPath, appleDeveloperTools)
	if _, inGit, err := forkspace.RepositoryRoot(repo); err == nil {
		out.Git.Repository = inGit
	}
	ctx, cancel := context.WithTimeout(context.Background(), 18*time.Second)
	defer cancel()
	rt, err := runtime.DetectContext(ctx, a.cfg.RuntimeName)
	var probeErr error
	if err == nil {
		out.Runtime.Target, probeErr = setupTarget(ctx, rt)
	}
	switch {
	case err != nil:
		out.Runtime.State, out.Runtime.Detail = "missing", sentence(firstLine(err))
	case probeErr != nil:
		out.Runtime.Name, out.Runtime.State = filepath.Base(rt.Name), "stopped"
		out.Runtime.Detail = runtimeTitle(rt.Name) + " is installed, and it is not running."
		out.Runtime.Filters = rt.SupportsFilteredNetwork()
	default:
		out.Runtime.Name, out.Runtime.State = filepath.Base(rt.Name), "ready"
		out.Runtime.Filters = rt.SupportsFilteredNetwork()
	}
	out.Image.Network, out.Image.Prepare = string(egress.Filtered), []string{"coop", "net", "setup"}
	if scaffold.Initialized(repo) {
		if access, err := box.ProjectNetworkAccess(ctx, a.cfg, repo); err == nil {
			out.Image.Network = string(access.Mode)
		}
	}
	if out.Image.Network == string(egress.Filtered) && fileExists(filepath.Join(repo, project.DockerfilePath(repo))) {
		// A run refuses a box Dockerfile nobody built: the build is a reviewed step of its own.
		out.Image.Prepare = []string{"coop", "build", "--egress", "filtered"}
		if out.Runtime.State == "ready" {
			// It only reads. Another error is a failure to look, which says nothing either way.
			err := box.ProjectBuildStatus(a.cfg.Clone(), rt, box.RunSpec{Repo: repo, Ctx: ctx}, a.network.admission())
			var required *box.ProjectBuildRequired
			if built := err == nil; built || errors.As(err, &required) {
				out.Image.Built = &built
				if required != nil && required.Approved && !required.Refused {
					out.Image.Prepare = []string{"coop", "build", approvedOnly}
				}
			}
		}
	}
	if out.Runtime.State == "ready" {
		img := box.ImageForRepo(repo, a.cfg.BaseImage, a.cfg.ImageOverride)
		_, skewed := box.BaseImageSkew(a.cfg, img)
		rebuild := skewed || rt.ImageIDContext(ctx, img) == ""
		out.Image.Rebuild = &rebuild
		if out.Runtime.Filters {
			ready := box.NetworkImagesReady(ctx, a.cfg, rt, repo)
			out.Image.NetworkReady = &ready
		}
	}
	if out.Image.Network != string(egress.Filtered) {
		out.Image.Prepare = []string{"coop", "build"}
		out.Image.Name = box.ImageForRepo(repo, a.cfg.BaseImage, a.cfg.ImageOverride)
		if out.Runtime.State == "ready" {
			built := rt.ImageIDContext(ctx, out.Image.Name) != ""
			out.Image.Built = &built
		}
	}
	return 0, printInitJSON(out)
}

// gitInitFolder is `git init` for a folder that has no repository: the project, on the
// person's yes, or a preview's private copy. The shared Git boundary refuses a folder without
// a repository on purpose, so this one command is built here.
func gitInitFolder(dir string, extra ...string) *exec.Cmd {
	cmd := exec.Command("git", append([]string{"-C", dir, "init", "-q"}, extra...)...)
	cmd.Env = forkspace.SetupGitEnv()
	return cmd
}

func (a *app) initPreview(repo string, p initPreview, c initChoices) (int, error) {
	if p.readiness {
		return a.initCheck(repo)
	}
	if p.commitChanges {
		p.request = p.publicationKey(c)
		recovered, err := a.recoverSetup(repo, p.request)
		if recovered != nil {
			out := initApplyJSON{Version: 1, Applied: true, Committed: recovered.Tip, Notices: recovered.Notices, Differences: []string{}, Uncommitted: []string{}}
			if err != nil {
				out.CommitError = sentence(ui.SafeInline(firstLine(err)))
			}
			return a.reportAppliedSetup(repo, p, out)
		}
		if err != nil {
			return 1, err
		}
	}
	plan, err := a.initPlan(repo, c)
	if err != nil {
		return 1, err
	}
	if p.plan {
		return 0, printInitJSON(plan)
	}
	out := initApplyJSON{Version: 1, Differences: []string{}, Notices: []initNoticeJSON{}, Uncommitted: []string{}}
	if !plan.Ready {
		// The digest can match a plan that still asks a question: nothing is stale, and
		// nothing can be written until the question has its answer.
		out.Plan = plan
		if err := printInitJSON(out); err != nil {
			return 1, err
		}
		return 1, nil
	}
	if plan.Digest != p.apply {
		out.Stale, out.Plan = true, plan
		if err := printInitJSON(out); err != nil {
			return 1, err
		}
		return 1, nil
	}
	if plan.Git.Init {
		if text, err := gitInitFolder(repo).CombinedOutput(); err != nil {
			return 1, initFailed("Could not create a Git repository", gitInitCause(string(text), err), "Fix the cause, then set the project up again.")
		}
	}
	// What setup's folders hold before and after, so a file the plan never showed is reported.
	// The plan ran on a copy, and this is the check on the project itself.
	before, err := setupTree(repo)
	if err != nil {
		return 1, setupFailure(repo, err)
	}
	var base *setupBase
	if p.commitChanges {
		base = currentSetupBase(repo)
	}
	c.langs, c.pins, c.instructions = plan.Detected.Stacks, plan.pins, plan.instructions
	apply := c
	apply.deferHooks = true
	done, err := a.scaffoldProject(repo, apply)
	if errors.Is(err, scaffold.ErrInstructionsChanged) {
		// AGENTS.md changed between the plan worked out above and the write: nothing was written
		// to it, and the plan of the file as it is now is the one to show.
		if out.Plan, err = a.initPlan(repo, c); err != nil {
			return 1, err
		}
		out.Stale = true
		if err := printInitJSON(out); err != nil {
			return 1, err
		}
		return 1, nil
	}
	if err != nil {
		return 1, setupFailure(repo, err)
	}
	if err := a.writeMCPStub(); err != nil {
		return 1, setupFailure(repo, err)
	}
	done.notices, err = box.FinishSetup(context.Background(), repo, c.langs, done.notices, false)
	if err != nil {
		return 1, setupFailure(repo, err)
	}
	out.Applied = true
	out.Notices = noticesJSON(done.notices)
	if plan.heldHooks != nil {
		out.Notices = append(out.Notices, *plan.heldHooks)
	}
	out.Differences, err = initDifferences(repo, plan.Changes)
	if err != nil {
		return 1, err
	}
	after, err := setupTree(repo)
	if err != nil {
		return 1, setupFailure(repo, err)
	}
	out.Differences = append(out.Differences, unplanned(before, after, plan.Changes, out.Differences)...)
	if len(out.Differences) == 0 {
		if err := plan.activateHooks(repo); err != nil {
			out.Differences = append(out.Differences, ".githooks")
			out.Notices = append(out.Notices, initNoticeJSON{Headline: "Git hooks were not enabled", Reason: ui.SafeInline(firstLine(err)), Action: "Review setup again before enabling hooks."})
		}
	}
	// A commit failure cannot turn a successful write into an invitation to apply it again.
	if base != nil && len(out.Differences) == 0 {
		p.notices = out.Notices
		out.Committed, err = a.commitApplied(repo, p, plan, before, base)
		if err != nil {
			out.CommitError = sentence(ui.SafeInline(firstLine(err)))
			if errors.Is(err, errSetupRefUncertain) {
				return 0, printInitJSON(out)
			}
		}
	}
	return a.reportAppliedSetup(repo, p, out)
}

func (a *app) reportAppliedSetup(repo string, p initPreview, out initApplyJSON) (int, error) {
	// The changes are made whether or not this list can be read, and the plan reports a list it
	// cannot read.
	if out.CommitError != "" && out.Committed != "" {
		out.CommitError += " Retry the original coop init --apply command to finish the index for " + shortCommitID(out.Committed) + "."
	} else if setup, err := a.uncommittedSetupFiles(repo); err == nil && len(setup.paths) > 0 {
		out.Uncommitted, out.UncommittedDigest = setup.paths, setup.digest
		out.Commit = []string{"coop", "init", "--commit", setup.digest, "--json"}
		if p.sign {
			out.Commit = append(out.Commit, "--sign")
		}
	}
	if err := printInitJSON(out); err != nil {
		return 1, err
	}
	if len(out.Differences) > 0 {
		return 1, nil
	}
	return 0, nil
}

func printInitJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func noticesJSON(notices []scaffold.Notice) []initNoticeJSON {
	out := []initNoticeJSON{}
	for _, n := range notices {
		out = append(out, initNoticeJSON{Headline: n.Headline, Reason: n.Reason, Action: n.Action})
	}
	return out
}

// initPlan works out what setup would change, on a mirror of the project.
func (a *app) initPlan(repo string, c initChoices) (*initPlanJSON, error) {
	// The same refusals `coop init` makes before it writes anything.
	if err := scaffold.CheckStack(repo, c.stack); err != nil {
		return nil, initFailed("Could not read the project's tool versions", sentence(firstLine(err)), "No files were changed.")
	}
	if err := scaffold.CheckGitignore(repo); err != nil {
		if refused := initUnreadableCoopignore(err, "coop init --plan --json", "No files were changed."); refused != nil {
			return nil, refused
		}
		return nil, initFailed("Could not update .gitignore", sentence(firstLine(err)), initFix(err), "No files were changed.")
	}
	_, inGit, gitErr := forkspace.RepositoryRoot(repo)
	if gitErr != nil {
		return nil, initFailed("Could not read the Git repository", sentence(firstLine(gitErr)), "No files were changed.")
	}
	plan := &initPlanJSON{
		Version:     1,
		Root:        repo,
		Initialized: scaffold.Initialized(repo),
		Git:         initPlanGitJSON{Repository: inGit, Init: !inGit && c.gitInit, HistoryUnreadable: inGit && loop.ShallowHistoryUnreadable(repo), Uncommitted: []string{}},
		Questions:   []initQuestionJSON{},
		Notices:     []initNoticeJSON{},
		Changes:     []initChangeJSON{},
		Effects:     []initEffectJSON{},
	}
	checkout, fork, err := forkspace.ResolveProjectBinding(repo)
	if err != nil {
		return nil, initFailed("Could not read the fork's binding", sentence(ui.SafeInline(firstLine(err))), "No files were changed.")
	}
	if fork != nil {
		plan.Fork = &initForkJSON{Name: fork.Name, Checkout: checkout}
	}
	c.langs = scaffold.DetectStacks(repo)
	folders, err := scaffold.SurveyFolders(repo)
	if err != nil {
		return nil, setupFailure(repo, err)
	}
	_, toolErr := os.Stat(filepath.Join(repo, ".tool-versions"))
	plan.Detected = initDetectedJSON{
		Stacks: orEmpty(c.langs), Languages: append(slices.Clone(orEmpty(c.langs)), scaffold.DetectLanguages(repo)...),
		ToolVersions: toolErr == nil, Subprojects: orEmpty(folders.Subprojects), Toolchains: []initToolchainJSON{},
	}
	if docker := scaffold.DetectDockerSetup(repo); docker != nil {
		plan.Detected.Dockerfile, plan.Detected.Compose = filepath.ToSlash(docker.Dockerfile), filepath.ToSlash(docker.Compose)
	}
	plan.Choices = initChoicesJSON{
		Agents:   initChoiceJSON{Available: agents.Scaffoldable(), Selected: orEmpty(c.agentDirs)},
		Services: initChoiceJSON{Available: slices.Clone(scaffold.ComposeServices), Selected: orEmpty(c.services)},
		Stack:    c.stack,
	}
	if !inGit && !c.gitInit {
		plan.Detected.docs(repo) // no mirror is made
		// Nothing Coop sets up works outside Git, and creating a repository is the person's call.
		plan.Questions = append(plan.Questions, initQuestionJSON{
			ID:       "git",
			Headline: "This folder is not a Git repository",
			Detail:   "co:op keeps each agent's work on Git branches, so the project has to be a Git repository.",
			Option:   "--git-init",
		})
		plan.Digest = plan.digest(c)
		return plan, nil
	}
	plan.Ready = true
	if p := scaffold.ProposeInstructions(repo); p.Add || p.Reason != "" {
		plan.Choices.Instructions = &initInstructionsJSON{
			Path: "AGENTS.md", Available: p.Add, Selected: c.addInstructions, Option: "--add-instructions", Reason: p.Reason, Text: p.Text, Replaces: p.Replaces,
		}
		if p.Add && c.addInstructions {
			c.instructions, plan.instructions = p, p
		}
	}
	unpinned := a.planToolchains(repo, plan, &c)
	if err := a.planChanges(repo, plan, c); err != nil {
		return nil, err
	}
	setup, err := uncommittedAmong(repo, plan.setupFiles)
	if err != nil {
		return nil, initFailed("Could not list the setup files that are not committed", sentence(ui.SafeInline(firstLine(err))), "No files were changed.")
	}
	// A .tool-versions listed above is committed by coop init --commit, and needs no notice.
	if plan.boxCopiesToolVersions && !slices.Contains(setup.paths, toolVersionsFile) {
		if notice := toolVersionsNeverCommitted(repo); notice != nil {
			plan.Notices = append(plan.Notices, *notice)
			plan.Git.ToolVersions = toolVersionsToCommit(repo)
		}
	}
	if unpinned != nil {
		plan.Notices = append(plan.Notices, *unpinned)
	}
	if !projectOwnsDockerfile(repo) {
		plan.Notices = append(plan.Notices, toolsBesideToolVersions(repo, folders, scaffold.Toolchains(repo, c.langs))...)
	}
	plan.Git.Uncommitted, plan.Git.UncommittedDigest = orEmpty(setup.paths), setup.digest
	plan.Digest = plan.digest(c)
	plan.ToolCheck = a.currentToolCheck(repo)
	return plan, nil
}

// projectOwnsDockerfile reports whether the project has a box Dockerfile a person wrote or edited, so
// its tools are decided there. Setup's own installs what .tool-versions lists.
func projectOwnsDockerfile(repo string) bool {
	return fileExists(filepath.Join(repo, project.DockerfilePath(repo))) && !scaffold.SetupDockerfile(repo)
}

// planToolchains records the languages the box cannot build. When the project names every
// version, it asks whether to pin them, or pins them when --pin-tools said yes. Otherwise it
// returns a notice, because Coop will not guess a version. With a
// .tool-versions in place setup writes the box Dockerfile too, as it does for any project that
// has one, and a run then waits for coop build: readiness names that command.
func (a *app) planToolchains(repo string, plan *initPlanJSON, c *initChoices) *initNoticeJSON {
	if projectOwnsDockerfile(repo) {
		return nil
	}
	missing := scaffold.Toolchains(repo, c.langs)
	var pins, added, replaced []string
	known, source, declared := true, "", ""
	for _, tc := range missing {
		plan.Detected.Toolchains = append(plan.Detected.Toolchains, initToolchainJSON{Name: tc.Name, Pins: tc.Pins, Source: tc.Source, Major: tc.Major, MajorFiles: tc.MajorFiles})
		source += goPinSource(tc) + versionsNamed(tc)
		declared += javaDeclared(tc) + versionsNamed(tc)
		if len(tc.Lines) > 0 {
			replaced = append(replaced, replaceLine(tc, codeSpan))
		} else {
			added = append(added, tc.Pins...)
		}
		for _, pin := range tc.Pins {
			pins = append(pins, pin)
			known = known && !strings.Contains(pin, "<version>")
		}
	}
	lines := "`" + strings.Join(pins, "`, `") + "`"
	headline, lacked := lacksHeadline(missing), lackedTools(missing)
	// Setup keeps the Dockerfile it wrote before, so one that lacks what a tool builds with goes first.
	first, lacks := "", scaffold.DockerfileLacks(repo, pins)
	if len(lacks) > 0 {
		first = "Delete " + project.DefaultDockerfile + ". "
	}
	switch {
	case len(missing) == 0 && len(lacks) == 0:
		return nil
	case len(missing) == 0:
		return &initNoticeJSON{
			Headline: "The box's Dockerfile is older than .tool-versions",
			Reason:   dockerfileLacks(lacks) + " coop build can fail, or each run downloads the tools' packages again.",
			Action:   first + "Then set the project up again, which writes it for the present .tool-versions.",
		}
	case len(replaced) > 0:
		// asdf reads a tool's first line, so a pin added after this one would change nothing, and
		// setup does not rewrite a line the project wrote.
		edit := "In .tool-versions, " + ui.List(replaced, "and")
		if len(added) > 0 {
			edit += ", and add `" + strings.Join(added, "`, `") + "`"
		}
		return &initNoticeJSON{
			Headline: headline,
			Reason:   "The box has no " + lacked + ", and .tool-versions names a copy on your computer or no version." + declared,
			Action:   first + edit + ". Then set the project up again.",
		}
	case !known:
		return &initNoticeJSON{
			Headline: headline,
			Reason:   "The box has no " + lacked + ", and the project does not name the exact version to install." + declared,
			Action:   first + "Add " + lines + " to .tool-versions with the versions you use, then set the project up again.",
		}
	case scaffold.ToolVersionsLinked(repo):
		// Setup adds lines only to a regular file, with or without --pin-tools: a write through
		// the link would change a file the project did not name.
		return &initNoticeJSON{
			Headline: headline,
			Reason:   "The box has no " + lacked + ", and .tool-versions is a link, which co:op does not write through.",
			Action:   first + "Add " + lines + " to the file .tool-versions links to, then set the project up again.",
		}
	case len(lacks) > 0:
		return &initNoticeJSON{
			Headline: headline,
			Reason:   "The box has no " + lacked + ". " + dockerfileLacks(lacks) + source,
			Action:   first + "Add " + lines + " to .tool-versions, then set the project up again.",
		}
	case c.pinTools:
		c.pins, plan.pins = pins, pins
	default:
		written := " to .tool-versions and write the box's Dockerfile, which coop build then builds."
		if fileExists(filepath.Join(repo, project.DockerfilePath(repo))) {
			written = " to .tool-versions, and coop build then installs what it lists."
		}
		plan.Questions = append(plan.Questions, initQuestionJSON{
			ID:       "tools",
			Headline: headline,
			Detail:   "The box has no " + lacked + ". co:op can add " + lines + written + source,
			Option:   "--pin-tools",
		})
	}
	return nil
}

// A pinned language can still lack the tool it builds with. Keep the
// language name for the format check and name only the missing tool here.
func missingTool(tc scaffold.Toolchain) string {
	if len(tc.Pins) == 1 {
		switch {
		case tc.Name == "Elixir" && strings.HasPrefix(tc.Pins[0], "erlang "):
			return "Erlang"
		case tc.Name == "Java" && strings.HasPrefix(tc.Pins[0], "maven "):
			return "Maven"
		case tc.Name == "Java" && strings.HasPrefix(tc.Pins[0], "gradle "):
			return "Gradle"
		}
	}
	return tc.Name
}

// lackedTools names what the box lacks, after "no": "Go or Rust toolchain", "pnpm".
func lackedTools(missing []scaffold.Toolchain) string {
	var languages, tools []string
	for _, tc := range missing {
		if name := missingTool(tc); tc.Tool || name != tc.Name {
			tools = append(tools, name)
		} else {
			languages = append(languages, tc.Name)
		}
	}
	if len(languages) > 0 {
		tools = append([]string{ui.List(languages, "or") + " toolchain"}, tools...)
	}
	return ui.List(tools, "or")
}

// lacksHeadline says what agents cannot do for lack of it.
func lacksHeadline(missing []scaffold.Toolchain) string {
	names := make([]string, 0, len(missing))
	for _, tc := range missing {
		if tc.Tool || missingTool(tc) != tc.Name {
			return "This project's box has no " + lackedTools(missing)
		}
		names = append(names, tc.Name)
	}
	return "Agents cannot build " + ui.List(names, "or") + " in this project's box"
}

// versionsNamed says which version file names a tool's version, for the files beside .tool-versions.
func versionsNamed(tc scaffold.Toolchain) string {
	out := ""
	for _, v := range tc.Named {
		if v.Version == "" {
			out += " " + ui.SafeInline(v.File) + " names the version of `" + v.Tool + "`."
			continue
		}
		out += " " + ui.SafeInline(v.File) + " names `" + v.Tool + " " + v.Version + "`."
		if v.Tool == "nodejs" {
			out += " The box has Node.js " + scaffold.BoxNodeMajor + "."
		}
	}
	return out
}

// toolsBesideToolVersions are notices for tools the project names and the box does not install, where
// setup offers no pin: versions the box build cannot install as written, versions on a later line of a
// tool, the version files below the root, a Node.js version co:op does not know, and the rest of the
// project's mise files. A box can write the files, so their names and contents are shown escaped.
func toolsBesideToolVersions(repo string, folders scaffold.Folders, offered []scaffold.Toolchain) []initNoticeJSON {
	var out []initNoticeJSON
	var short, latest []string
	for _, v := range scaffold.ShortVersions(repo) {
		short = append(short, v.Tool+" "+v.Version)
		latest = append(latest, v.Tool+" latest:"+v.Version)
	}
	if len(short) > 0 {
		out = append(out, initNoticeJSON{
			Headline: "The box build needs whole versions in .tool-versions",
			Reason:   ".tool-versions names " + codeList(short) + ". asdf installs the box's tools and does not choose a release for a partial version, so coop build fails.",
			Action:   "Write each version in full, or write " + codeList(latest) + " to install the newest release when the box is built.",
		})
	}
	var later []string
	for _, v := range scaffold.LaterVersions(repo) {
		later = append(later, v.Tool+" "+v.Version)
	}
	if len(later) > 0 {
		out = append(out, initNoticeJSON{
			Headline: "The box installs every line of a tool in .tool-versions",
			Reason:   "Later lines of a tool name " + codeList(later) + ". asdf on your computer reads only the first line of each tool.",
			Action:   "Remove each version you do not use, so the box build does not install it.",
		})
	}
	nested, unread := scaffold.NestedToolVersions(repo, folders.ToolVersions, offered, maxListed)
	unreadFiles := "co:op did not read " + ui.Count(unread, "more .tool-versions file") + ". "
	if len(nested) > 0 {
		reason := ""
		for _, f := range nested {
			reason += ui.SafeInline(f.File) + " names " + codeList(f.Versions) + ". "
		}
		if unread > 0 {
			reason += unreadFiles
		}
		out = append(out, initNoticeJSON{
			Headline: "The box installs only the versions in the root .tool-versions",
			Reason:   reason + "The box does not install these versions, so the tools do not run in those folders.",
			Action:   "Add each version to the root .tool-versions. A tool's line can list several, such as `golang 1.26.5 1.25.1`.",
		})
	} else if unread > 0 {
		// Nothing is known to be wrong, so there is nothing to do about it.
		out = append(out, initNoticeJSON{
			Headline: "Only some folders' .tool-versions files were checked",
			Reason:   unreadFiles + "The box installs every version the others name.",
		})
	}
	nodes, boxNode, unread := scaffold.NestedNodeVersions(repo, folders.NodeVersions, offered, maxListed)
	unreadFiles = "co:op did not read " + ui.Count(unread, "more .nvmrc or .node-version file") + "."
	if len(nodes) > 0 {
		var named []string
		for _, v := range nodes {
			named = append(named, v.File+" "+v.Version)
		}
		reason := "The box runs Node.js " + ui.SafeInline(boxNode) + " in every folder. These files name another version: " + codeList(named) + "."
		if unread > 0 {
			reason += " " + unreadFiles
		}
		out = append(out, initNoticeJSON{
			Headline: "Some folders name another Node.js than the box runs",
			Reason:   reason,
			Action:   "To use a folder's version there, name it in a .tool-versions in that folder, and add it to the root .tool-versions after any version the other folders use.",
		})
	} else if unread > 0 {
		out = append(out, initNoticeJSON{
			Headline: "Only some folders' Node.js version files were checked",
			Reason:   unreadFiles + " The others name no version the box lacks.",
		})
	}
	if v := scaffold.UnknownNodeVersion(repo); v.Version != "" {
		out = append(out, initNoticeJSON{
			Headline: "co:op does not know the Node.js version " + v.File + " names",
			Reason:   v.File + " says " + codeSpan(v.Version) + ". The box has Node.js " + scaffold.BoxNodeMajor + ".",
			Action:   "If the project needs another version, add `nodejs <version>` to .tool-versions.",
		})
	}
	files, leftover, unreadable := scaffold.MiseLeftovers(repo, offered)
	if len(leftover) == 0 && unreadable == "" {
		return out
	}
	var reasons []string
	if len(leftover) > 0 {
		verb := " names "
		if len(files) > 1 {
			verb = " name "
		}
		reasons = append(reasons, listOf(files, ui.SafeInline)+verb+codeList(leftover)+", which .tool-versions does not.")
	}
	if unreadable != "" {
		reasons = append(reasons, "co:op could not read the tools in "+ui.SafeInline(unreadable)+".")
	}
	return append(out, initNoticeJSON{
		Headline: "The box installs tools only from .tool-versions",
		Reason:   strings.Join(reasons, " "),
		Action:   "Add a line to .tool-versions for each tool your agents need.",
	})
}

// maxListed bounds how many names from a project's file one notice lists.
const maxListed = 8

// codeSpan marks text from a project's file as code. A backtick in it would end the mark early.
func codeSpan(text string) string {
	return "`" + strings.ReplaceAll(ui.SafeInline(text), "`", "'") + "`"
}

func codeList(items []string) string { return listOf(items, codeSpan) }

// listOf is the first maxListed items, each as show gives it, and how many more there are.
func listOf(items []string, show func(string) string) string {
	var out []string
	for _, item := range items[:min(len(items), maxListed)] {
		out = append(out, show(item))
	}
	if more := len(items) - maxListed; more > 0 {
		out = append(out, fmt.Sprintf("%d more", more))
	}
	return ui.List(out, "and")
}

// goPinSource says which go.mod line a proposed Go version comes from and how to choose another,
// so the oldest release a module supports is not read as the release the project builds with.
func goPinSource(tc scaffold.Toolchain) string {
	if tc.Source == "" || len(tc.Pins) != 1 {
		return ""
	}
	version := strings.TrimPrefix(tc.Pins[0], "golang ")
	from := " Go " + version + " comes from the toolchain directive in go.mod."
	if tc.Source == scaffold.GoDirective {
		from = " Go " + version + " comes from the go directive in go.mod, the oldest release the module supports. A newer release also builds the files and runs the tests that require it."
	}
	return from + " To use another release, add a `golang` line with it to .tool-versions before you apply this plan."
}

// javaDeclared says which Java major version the project's build files declare and what is still
// to choose, or that the files do not settle one. A project that declares none adds nothing.
func javaDeclared(tc scaffold.Toolchain) string {
	files := ui.List(tc.MajorFiles, "and")
	switch {
	case len(tc.MajorFiles) == 0:
		return ""
	case tc.Major == "":
		return " The Java versions declared in " + files + " differ or are computed, so the Java version is not known."
	case len(tc.MajorFiles) == 1:
		files += " declares"
	default:
		files += " declare"
	}
	return " " + files + " Java " + tc.Major + ". The distribution and patch release for the `java` line are still to choose."
}

func orEmpty(list []string) []string {
	if list == nil {
		return []string{}
	}
	return list
}

// planChanges runs setup on a mirror of repo and records how the mirror changed.
func (a *app) planChanges(repo string, plan *initPlanJSON, c initChoices) error {
	dir, err := forkspace.GitScratchDir(repo)
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	// The mirror keeps the project's folder name: nothing setup writes names the folder, but a
	// path in an error message should read like the project's.
	mirror := filepath.Join(dir, filepath.Base(repo))
	if err := os.Mkdir(mirror, 0o755); err != nil {
		return err
	}
	if err := scaffold.Mirror(repo, mirror); err != nil {
		if errors.Is(err, scaffold.ErrMirrorTooLarge) || errors.Is(err, scaffold.ErrMirrorTooWide) {
			return initFailed("Could not preview the changes", sentence(err.Error()), "Run coop init in a terminal to set this project up.")
		}
		return setupFailure(repo, err)
	}
	if len(c.services) > 0 {
		// Setup edits the project's own Compose file, which may be in a folder the mirror leaves out.
		if p, err := project.Load(repo); err == nil {
			if err := scaffold.MirrorFile(repo, mirror, p.ComposeRel()); err != nil {
				return setupFailure(repo, err)
			}
		}
	}
	// From the mirror as copied, before setup runs in it.
	plan.Detected.docs(mirror)
	if setupFilesApply(repo) {
		if plan.setupFiles, err = a.setupFiles(repo, mirror); err != nil {
			return initFailed("Could not list the setup files that are not committed", sentence(ui.SafeInline(firstLine(err))), "No files were changed.")
		}
	}
	// The hooks path decides whether setup points Git at .githooks. An empty template keeps
	// Git's sample hooks, and anything a person put in their own template, out of the mirror.
	var hooksBefore string
	var hooksSet bool
	if plan.Git.Repository {
		hooksBefore, hooksSet, err = scaffold.ReadHooksPath(repo)
		if err != nil {
			return setupFailure(repo, err)
		}
	}
	if err := gitInitFolder(mirror, "--template=").Run(); err != nil {
		return initFailed("Could not preview the changes", "Git could not create a scratch repository.", "Check that Git is installed, then try again.")
	}
	if !plan.Git.Repository {
		hooksBefore, hooksSet, err = scaffold.ReadHooksPath(mirror)
		if err != nil {
			return setupFailure(repo, err)
		}
	}
	if hooksSet {
		if err := scaffold.SetHooksPath(mirror, hooksBefore); err != nil {
			return initFailed("Could not preview the changes", "Git refused this repository's core.hooksPath value.", "Fix or unset core.hooksPath, then try again.")
		}
	}
	if err := scaffold.MirrorTracked(repo, mirror); err != nil {
		return setupFailure(repo, err)
	}
	before, err := scaffold.Tree(mirror)
	if err != nil {
		return err
	}
	var done initDone
	err = scaffold.Scratch(func() (err error) {
		done, err = a.scaffoldProject(mirror, c)
		return err
	})
	if err != nil {
		// Setup would stop here. The reason names the mirror's copy of the file, so the mirror's
		// folder is replaced by the project's, in both forms macOS gives a temporary path.
		reason := pathReason(mirror, "create", err)
		real, _ := filepath.EvalSymlinks(mirror)
		for _, at := range []string{real, mirror} {
			if at != "" {
				reason = strings.ReplaceAll(reason, at, repo)
			}
		}
		return initFailed("co:op cannot set this project up as it is", sentence(ui.SafeInline(reason)), initFix(err), "No files were changed.")
	}
	after, err := scaffold.Tree(mirror)
	if err != nil {
		return err
	}
	plan.Notices = noticesJSON(done.notices)
	plan.boxCopiesToolVersions = scaffold.BoxCopiesToolVersions(mirror)
	paths := make([]string, 0, len(after))
	for p := range after {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		now, was := after[p], before[p]
		_, existed := before[p]
		if existed && was.Kind == now.Kind && was.Sum == now.Sum && was.Target == now.Target && was.Mode == now.Mode {
			continue
		}
		change := initChangeJSON{Path: p, Action: "create", Kind: now.Kind, Target: now.Target, AfterSum: now.Sum}
		if now.Kind == "file" {
			change.Mode = fmt.Sprintf("%04o", now.Mode)
			if now.HasTxt {
				change.After = &now.Text
			}
		}
		if existed {
			change.Action, change.BeforeSum = "change", was.Sum
			if was.HasTxt {
				change.Before = &was.Text
			}
		}
		plan.Changes = append(plan.Changes, change)
	}
	// A single review can cover a newly generated box. An existing recipe
	// or a wider build context still goes through the normal build review.
	const df = project.DefaultDockerfile
	pins := after[toolVersionsFile]
	if !plan.Initialized && plan.Fork == nil && before[df].Kind == "" && after[df].HasTxt &&
		after[df+".dockerignore"].Text == scaffold.ToolchainDockerignore &&
		pins.HasTxt && len(pins.Text) <= toolVersionsLimit && strings.IndexFunc(pins.Text, toolVersionsHiddenRune) < 0 &&
		strings.Count(pins.Text, "\n") < toolVersionsLineLimit {
		if recipe, err := scaffold.ToolchainDockerfile([]byte(pins.Text)); err == nil && recipe == after[df].Text {
			plan.SetupBuild = box.SetupBuildDigest(context.Background(), repo, mirror, a.cfg.RuntimeName)
			if plan.SetupBuild != "" {
				plan.BuildTools = pins.Text
			}
		}
	}
	if plan.Git.Init {
		plan.Effects = append(plan.Effects, initEffectJSON{Kind: "git_init", Detail: "Create a Git repository in this folder"})
	}
	hooksAfter, _, err := scaffold.ReadHooksPath(mirror)
	if err != nil {
		return setupFailure(repo, err)
	}
	if !hooksSet && hooksAfter == ".githooks" {
		plan.reviewHooks(repo)
	}
	if path := a.cfg.MCPFile; path != "" && !fileExists(path) {
		plan.Effects = append(plan.Effects, initEffectJSON{Kind: "settings_file", Detail: "Create an empty list of MCP servers at " + path})
	}
	return nil
}

// digest names this plan: the folder, the choices and every change with the state it starts from.
// File text is left out, because the sums already cover it.
func (p *initPlanJSON) digest(c initChoices) string {
	type change struct{ Path, Action, Kind, Mode, Target, Before, After string }
	// Whether the setup files or .tool-versions are committed changes nothing setup writes.
	git := p.Git
	git.Uncommitted, git.UncommittedDigest, git.ToolVersions = nil, "", nil
	changes := []change{}
	for _, ch := range p.Changes {
		changes = append(changes, change{ch.Path, ch.Action, ch.Kind, ch.Mode, ch.Target, ch.BeforeSum, ch.AfterSum})
	}
	body, _ := json.Marshal(struct {
		Version    int
		Root       string
		Ready      bool
		Git        initPlanGitJSON
		Stack      string
		Langs      []string
		Agents     []string
		Services   []string
		Changes    []change
		Effects    []initEffectJSON
		Questions  []initQuestionJSON
		Pins       []string
		SetupBuild string
	}{p.Version, p.Root, p.Ready, git, c.stack, c.langs, c.agentDirs, c.services, changes, p.Effects, p.Questions, c.pins, p.SetupBuild})
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// setupTree is what the folders setup reads and writes hold now, by path.
func setupTree(repo string) (map[string]scaffold.TreeEntry, error) {
	dir, err := forkspace.GitScratchDir(repo)
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	if err := scaffold.Mirror(repo, dir); err != nil {
		return nil, err
	}
	return scaffold.Tree(dir)
}

// unplanned lists the paths that changed between two trees and are not in the plan, leaving
// out the ones already listed.
func unplanned(before, after map[string]scaffold.TreeEntry, changes []initChangeJSON, listed []string) []string {
	known := map[string]bool{}
	for _, ch := range changes {
		known[ch.Path] = true
	}
	for _, p := range listed {
		known[p] = true
	}
	out := []string{}
	for p, now := range after {
		if was, ok := before[p]; (!ok || was != now) && !known[p] {
			out = append(out, p)
		}
	}
	for p := range before {
		if _, ok := after[p]; !ok && !known[p] {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

// initDifferences lists the planned paths that do not hold what the plan said. The plan ran on
// a mirror, so this is the check that the project itself ended up the same.
func initDifferences(repo string, changes []initChangeJSON) ([]string, error) {
	root, err := os.OpenRoot(repo)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	out := []string{}
	for _, ch := range changes {
		rel := filepath.FromSlash(ch.Path)
		info, err := root.Lstat(rel)
		ok := err == nil
		switch {
		case !ok:
		case ch.Kind == "folder":
			ok = info.IsDir()
		case ch.Kind == "link":
			target, err := root.Readlink(rel)
			ok = err == nil && target == ch.Target
		default:
			ok = info.Mode().IsRegular() && fmt.Sprintf("%04o", info.Mode().Perm()) == ch.Mode
			if ok && !strings.HasPrefix(ch.AfterSum, "size:") {
				data, err := root.ReadFile(rel)
				sum := sha256.Sum256(data)
				ok = err == nil && hex.EncodeToString(sum[:]) == ch.AfterSum
			}
		}
		if !ok {
			out = append(out, ch.Path)
		}
	}
	return out, nil
}
