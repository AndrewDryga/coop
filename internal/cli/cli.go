// Package cli is the command-line surface: it parses argv, resolves the config
// and runtime, and dispatches to the box engine and scaffolder. The routing:
// bare `coop` prints help (running an agent is explicit), `coop <agent>` runs a
// named agent, known subcommands run their command, and an unrecognized command is
// an error — raw commands run in the box explicitly, via `coop run -- <cmd>`.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/AndrewDryga/coop/internal/acpctl"
	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkctl"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/loop"
	"github.com/AndrewDryga/coop/internal/preset"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/ui"
	"go.yaml.in/yaml/v3"
)

// Version is the tool version, reported by `coop version`. Defaults to "dev" and
// is overridden at build time via -ldflags (GoReleaser and the Makefile).
var Version = "dev"

// resolveVersion returns the -ldflags version if set, otherwise the module
// version embedded by `go install pkg@version`, otherwise "dev".
func resolveVersion() string {
	if Version != "dev" {
		return Version
	}
	if bi, ok := debug.ReadBuildInfo(); ok {
		if v := bi.Main.Version; v != "" && v != "(devel)" {
			return v
		}
	}
	return Version
}

type app struct {
	editor              *editorSession
	editorLease         *editorLease
	desktopRecovery     net.Conn
	desktop             *os.File  // registrations for this desktop service launch, nil for ordinary commands
	started             time.Time // when this command started, for the Starting line's setup time
	cfg                 *config.Config
	rt                  runtime.Runtime
	statusProbe         statusRuntimeProbe
	desktopStatus       bool                                         // the window reads Git history, worktrees and accounts separately
	rtSet               bool                                         // whether rt has been detected yet (ensureRuntime is lazy — see below)
	argv                []string                                     // the invocation, so a remedy can name the command to repeat
	loginProvider       string                                       // presentation context for the shared sign-in flow, including provider-first aliases
	sweptRepos          map[string]bool                              // repos already swept for orphaned boxes this process (see sweepOrphanBoxes)
	sweptNetworks       bool                                         // orphaned coop networks already swept this process (they are not per repo)
	settledNetworkRuns  bool                                         // interrupted filtered runs already settled this process (see settleInterruptedFilteredRuns)
	tempReapPending     bool                                         // Main's process may start the daily temp sweep once, from a box launch (see startTempReap)
	preset              *preset.Preset                               // the run's loaded preset (from the who-runs slot), carried into each RunSpec (see applyPreset)
	network             networkFlags                                 // this launch's --egress/--allow-domain/--egress-rules, resolved by box.AdmitNetwork
	ssh                 []project.SSHHost                            // this launch's --ssh hosts (run, shell and agent only), asked about before the box starts
	acpCapture          *box.CapturedEgress                          // an ACP supervisor's startup policy; children get a reference to it or a refresh's (currentACPCapture)
	acpAdmission        acpAdmit                                     // a filtered `coop acp` supervisor's startup admission, run again by its refresh
	acpHoldAdmission    acpAdmit                                     // the rules a child that holds prompts runs under, admitted each time one starts
	acpRefresh          *acpNetworkRefresh                           // a filtered `coop acp` session's move onto newly approved policies; set before serving
	acpServe            *acpServeRouter                              // an editor session's stable serve ports, forwarded to its live box
	acpBoxWait          *acpBoxWait                                  // an editor session's wait for a project box that cannot start yet; set before serving
	acpLabel            string                                       // this editor session's --label, for coop status
	acpPeers            []agents.Target                              // exact ad-hoc peers whose accounts a filtered ACP supervisor freezes for its children
	acpBrokeredMCP      []string                                     // MCP servers the session's boxes reach through the credential broker, named in each thread's network notice
	acpNetworkTargets   []agents.Target                              // exact provider/accounts admitted at startup, including optional warm/probe choices; never re-derived
	acpAccountBindings  map[string]acpAccountBinding                 // filtered child-only account/default handoff, checked against its reloaded preset before mounts
	acpResume           *acpctl.ResumeState                          // consumed once before admission; restored by the supervisor afterward
	acpChildren         acpChildGroups                               // the process groups of the inner ACP children this process started (removeACPServices)
	acpChildDirFailed   sync.Once                                    // says once that a child reports nothing back (newACPChildDir)
	acpTaskChannels     sync.WaitGroup                               // removals of killed children's task-channel volumes still running (removeACPTaskChannel)
	beforeSignRefUpdate func(repo, ref, oldHead, newHead string)     // test seam for a concurrent signing ref move
	acpModels           func(agent string) ([]agents.Model, error)   // test seam for account-scoped model refresh; nil → a real ACP box
	acpSupervise        func([]string, *acpctl.Control) (int, error) // test seam; nil → the real stdio supervisor
	admitNetwork        admitNetworkFunc                             // test seam for an ACP supervisor's admission; nil → box.AdmitNetwork
	forkLoopRun         func(loop.RunSpec) (int, error)              // test seam for a fork scheduler's loop passes; nil → the loop engine
	evalRunBox          boxRunner                                    // test seam for eval trial boxes; nil → box.Run
	completionTitles    map[string]string                            // the titles of the task ids completion offers, listed beside them in zsh
}

// ensureRuntime lazily detects and caches the container runtime the first time a box-running command
// needs it. Pure-local families (tasks, credentials, models, init, secrets, fork ls/path,
// group help) never call it, so they work with no runtime installed. A command that does gets the
// actionable "runtime not found".
func (a *app) ensureRuntime() error {
	return a.ensureRuntimeContext(context.Background())
}

func (a *app) ensureRuntimeContext(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if a.rtSet {
		return nil
	}
	rt, err := runtime.DetectContext(ctx, a.cfg.RuntimeName)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Automatic selection prefers Docker, so landing anywhere else while Docker is installed means
	// its daemon did not answer. Say so once: otherwise a person whose boxes and images live on
	// Docker silently gets a different runtime — and then an "image isn't built" they cannot
	// explain — just because they opened a terminal before Docker Desktop finished starting.
	if a.cfg.RuntimeName == "" && rt.Name != "docker" {
		if _, installed := exec.LookPath("docker"); installed == nil {
			ui.Note("Docker is installed but its daemon did not answer, so this is running on %s. Start Docker to use it, or set COOP_RUNTIME to choose.", runtimeTitle(rt.Name))
		}
	}
	a.rt, a.rtSet = rt, true
	return nil
}

// Main is the process entry point. It returns the exit code to pass to os.Exit.
func Main(argv []string) int {
	started := time.Now() // an interactive launch's Starting line counts from here
	// A socket-activated inspector must not read or initialize user settings
	// or run the background updater. Its state directory is its only input.
	if len(argv) >= 2 && argv[0] == "sessions" && argv[1] == "inspect" && !helpAsked(argv) {
		return reportExit((&app{}).cmdSessions(argv[1:]))
	}
	if len(argv) == 1 && argv[0] == "__desktop-acp-host" {
		return desktopACPHost(os.Stdin, os.Stdout)
	}
	var recovery net.Conn
	if len(argv) > 0 && argv[0] == "acp" && os.Getenv("COOP_DESKTOP_ACP") == "1" {
		recovery = desktopACPChannel()
		if recovery != nil {
			defer recovery.Close()
		}
	}
	if len(argv) == 1 && argv[0] == desktopCleanupCommand {
		return watchDesktopServices()
	}
	var desktop *os.File
	if raw := os.Getenv(desktopUpEnv); raw != "" && len(argv) > 0 && argv[0] == "up" {
		_ = os.Unsetenv(desktopUpEnv)
		var err error
		desktop, err = desktopServicePipe(raw)
		if err != nil {
			return reportExit(1, fmt.Errorf("track desktop services: %w", err))
		}
		defer desktop.Close()
	}
	if len(argv) > 0 && argv[0] == box.ApplePublishCommand {
		return box.RunApplePublisher(argv[1:])
	}
	if len(argv) > 0 && argv[0] == box.LifelineCommand {
		return box.RunLifeline(argv[1:]) // a launch's own helper: it reads no settings
	}
	var unread []string // the settings files help or doctor goes on without
	cfg, settingsErr := config.Load()
	if settingsErr != nil {
		// The version reads no settings, and which build is installed is worth knowing most when
		// they are broken. Help and doctor are what a person repairs them with, so those name the
		// problem first and go on without that file. Every other command stops here.
		if len(argv) > 0 && isVersionCommand(argv[0]) {
			return cmdVersion(argv[1:], &config.Config{})
		}
		reportExit(1, settingsErr)
		var err error
		if cfg, unread, err = config.LoadReadable(); err != nil || !runsWithBrokenSettings(argv) {
			return 1
		}
		if slices.Contains(unread, cfg.ConfFile()) {
			cfg.NoUpdateCheck = true // the file that may turn the check off was not read
		}
	}
	jsonErrors = wantsJSON(argv)
	useServerAccounts(cfg)
	cfg.EnsureSettingsGitignore()
	if !detachedWorkerReexec(argv) {
		// Once a day, check for a newer coop in the background and mention it as the command's
		// parting line (deferred, so it runs on every return path). See startUpdateCheck.
		defer startUpdateCheck(cfg, argv)()
		defer forkspace.CloseGitViews() // the trusted git views of every repository this process touched
	}

	// Bare `coop`, help, and version all work without a container runtime. Bare
	// `coop` prints help rather than launching an agent — running one is explicit
	// (`coop claude`), so a stray `coop` never turns an agent loose on the cwd.
	if len(argv) == 0 {
		printHelp(cfg)
		return 0
	}
	switch argv[0] {
	case "help", "-h", "--help":
		// `coop help <cmd> [<sub>]` shows that command's help — the same page as
		// `coop <cmd> [<sub>] --help`. Bare `coop help` (or -h/--help) is the top-level menu.
		if argv[0] == "help" && len(argv) > 1 {
			if err := checkHelpArgs(argv[1:]); err != nil {
				return reportExit(2, err)
			}
			if argv[1] == "--all" { // the whole manual: docs/cli.md's bytes (see RenderManual), then this project's presets
				fmt.Print(RenderManual() + presetManualPages(cfg))
				return 0
			}
			// `coop help help` is the top-level menu, which has no subtopics: a word after it is
			// refused like any command's extra argument, not answered with the menu.
			if argv[1] == "help" && len(argv) > 2 && argv[2] != "-h" && argv[2] != "--help" {
				return reportExit(2, &ui.UsageError{
					Headline: fmt.Sprintf("Unexpected argument %q for %q", argv[2], "coop help help"),
					Rows:     [][2]string{{"Usage:", "coop help <command>"}, {"See available commands:", "coop help"}},
				})
			}
			return reportExit(helpForPath(helpPath(argv[1:]), cfg, true))
		}
		printHelp(cfg)
		return 0
	}
	if isVersionCommand(argv[0]) {
		return cmdVersion(argv[1:], cfg)
	}

	// `-h`/`--help` (or a bare `help` arg) before any `--` asks for COOP's page for the command
	// path that was typed — including a registered agent, whose own CLI is reached explicitly with
	// `coop <agent> -- --help`. It resolves without a runtime, a login, or the command's own
	// required arguments, because nothing is being run.
	if helpAsked(argv) {
		return reportExit(helpForPath(helpPath(argv), cfg, false))
	}

	// Naming the base hashes the whole box definition, about a millisecond. What a shell runs at every
	// Tab or prompt, like the help and the version above, never names an image.
	switch argv[0] {
	case "completion", "__complete", "__complete-zsh", "prompt":
	default:
		box.ResolveBaseImage(cfg)
	}

	// The runtime is detected lazily (a.ensureRuntime), only by box-running commands — so pure-local
	// families work with no container runtime installed. See dispatch and resolveLaunchImage. The
	// daily temp sweep waits for a box launch too, which keeps the process alive to finish it (see
	// startTempReap); a detached worker reaches one only after it has proved its reservation.
	a := &app{cfg: cfg, argv: argv, tempReapPending: true, started: started, desktop: desktop, desktopRecovery: recovery}
	for _, path := range unread { // only doctor gets here with one
		ui.Note("Checking without %s", ui.SafeInline(tildeify(path)))
	}
	code, err := a.dispatch(argv)
	if settingsErr != nil && code == 0 {
		code = 1 // the settings are still broken, whatever doctor found
	}
	return reportExit(code, err)
}

// runsWithBrokenSettings reports whether argv asks for help or is coop doctor.
func runsWithBrokenSettings(argv []string) bool {
	if len(argv) == 0 {
		return true
	}
	switch argv[0] {
	case "help", "-h", "--help", "doctor":
		return true
	}
	return helpAsked(argv)
}

// checkHelpArgs refuses what `coop help` cannot take, like every other command refuses an unknown
// option: its one option, --all, comes first; -h and --help are accepted anywhere; any other option
// before the topic is a typo, never read as an empty topic and answered with a page. Once a topic
// word is named, the rest is that command's own line (`coop help tasks ls --all`), which help does
// not run, so it is not checked; nor are words after "--".
func checkHelpArgs(args []string) error {
	for i, arg := range args {
		switch {
		case arg == "--":
			return nil
		case arg == "-h" || arg == "--help" || (arg == "--all" && i == 0):
		case strings.HasPrefix(arg, "-"):
			valid := []string{"--all"}
			if i > 0 { // --all is help's option, not the topic's: never suggest it after one
				valid = nil
			}
			return ui.UnknownOptionAmong(arg, "coop help", valid)
		case args[0] == "--all": // the manual has no topic
			return extraArgErr(arg, "coop help", "coop help --all", nil)
		default: // the topic: what follows belongs to its command
			return nil
		}
	}
	return nil
}

// isVersionCommand is the one list of the version's spellings, so a broken settings file cannot
// stop a spelling the normal path accepts.
func isVersionCommand(arg string) bool { return arg == "version" || arg == "-v" || arg == "--version" }

// cmdVersion prints the build. It takes no arguments, like every no-argument command, and
// `coop version --help` prints its page rather than a self-referential error.
func cmdVersion(args []string, cfg *config.Config) int {
	if helpRequested(args) {
		return reportExit(helpForPath([]string{"version"}, cfg, false))
	}
	if err := rejectArgs("version", args); err != nil {
		return reportExit(2, err)
	}
	fmt.Println("coop " + resolveVersion())
	return 0
}

// reportExit renders a command's error the way its kind deserves and returns the process exit code:
// rejected input gets the shared usage block (see ui.UsageError) and exit 2, a runtime failure drawn
// in that same block (ui.CommandFailed) exits 1 because the input was fine, a launch section that
// already rendered its own failure (ui.Fail) is not repeated, and everything else gets one ✗ line.
func reportExit(code int, err error) int {
	if err != nil {
		usage := asUsage(err)
		defer func() {
			if !jsonErrors || errors.Is(err, ui.ErrJSONWritten) {
				return
			}
			var shown *reportedBlock
			switch {
			case errors.As(err, &shown):
				printJSONError(shown.block, err, code)
			case !errors.Is(err, ui.ErrReported):
				printJSONError(usage, err, code)
			}
		}()
		switch {
		case usage != nil:
			ui.PrintUsageError(usage)
			if code <= 0 {
				code = usage.ExitCode
				if code == 0 {
					code = 2
				}
			}
		case errors.Is(err, ui.ErrReported):
		default:
			ui.Error("%s", safeErrorText(err))
		}
		if code == 0 {
			code = 1
		}
	}
	if code < 0 {
		code = 1
	}
	return code
}

// jsonErrors is set for a command run with --json: its failure is also printed on stdout as one
// JSON object, so a program reads why it failed without parsing the block meant for a person.
var jsonErrors bool

// wantsJSON reports --json among coop's own arguments: an argument after -- belongs to the agent.
func wantsJSON(argv []string) bool {
	for _, arg := range argv {
		if arg == "--" {
			return false
		}
		if arg == "--json" {
			return true
		}
	}
	return false
}

// jsonError is the object a --json command prints on stdout when it fails.
type jsonError struct {
	Error jsonErrorBody `json:"error"`
}

type jsonErrorBody struct {
	Headline string      `json:"headline"`
	Cause    string      `json:"cause,omitempty"`
	Rows     [][2]string `json:"rows,omitempty"` // label, then the command or sentence
	ExitCode int         `json:"exit_code"`
}

func printJSONError(usage *ui.UsageError, err error, code int) {
	body := jsonErrorBody{Headline: safeErrorText(err), ExitCode: code}
	if usage != nil {
		body.Headline, body.Cause, body.Rows = usage.Headline, usage.Cause, usage.Rows
	}
	if body.ExitCode <= 0 {
		body.ExitCode = 1
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetEscapeHTML(false) // rows hold commands such as coop fork <name>
	_ = enc.Encode(jsonError{Error: body})
}

// safeErrorText is err's message with the text a box could have chosen escaped: an error can quote
// a project.yaml key, a file name or git's output. Line breaks and tabs stay, since errors put them
// there on purpose; each line is escaped by itself. Text an error quotes exactly as written is
// escaped whole first, so a newline inside a key or a file name a box chose cannot start a line of
// its own.
func safeErrorText(err error) string {
	msg := err.Error()
	for _, quoted := range quotedAsWritten(err) {
		if strings.ContainsAny(quoted, "\r\n") {
			msg = strings.ReplaceAll(msg, quoted, ui.SafeInline(quoted))
		}
	}
	lines := strings.Split(msg, "\n")
	for i, line := range lines {
		cells := strings.Split(line, "\t")
		for j, cell := range cells {
			cells[j] = ui.SafeInline(cell)
		}
		lines[i] = strings.Join(cells, "\t")
	}
	return strings.Join(lines, "\n")
}

// quotedAsWritten is the text err's parts quote as written: the problems yaml lists one a line,
// which name an unknown key and a short value whole, and the paths a file operation names.
func quotedAsWritten(err error) []string {
	var quoted []string
	var problems *yaml.TypeError
	if errors.As(err, &problems) {
		quoted = append(quoted, problems.Errors...)
	}
	var path *fs.PathError
	if errors.As(err, &path) {
		quoted = append(quoted, path.Path)
	}
	var link *os.LinkError
	if errors.As(err, &link) {
		quoted = append(quoted, link.Old, link.New)
	}
	return quoted
}

// refusalExit is the exit code for a command that refuses err: 2 for rejected input, or the code a
// command failure drawn in the same block carries (ui.CommandFailed: 1), such as accounts that could
// not be listed. Paths that can refuse for either reason return it instead of a flat 2.
func refusalExit(err error) int {
	if usage := asUsage(err); usage != nil && usage.ExitCode != 0 {
		return usage.ExitCode
	}
	return 2
}

// asUsage is where a failure REPORTED AS DATA becomes the block a person reads. The engines below
// the CLI keep rendering at the edges (internal/importdag_test.go), so they hand up the parts —
// where the problem is, what is wrong, what to change — and the terminal's owner draws them in the
// one shape every refusal uses. Anything that already is a ui.UsageError passes through unchanged.
func asUsage(err error) *ui.UsageError {
	var fallback *box.FilesystemFallbackError
	if errors.As(err, &fallback) {
		// Cleanup can add a separate failure after mount preparation refuses.
		// Generic rendering retains every cause instead of selecting just one.
		if !singleErrorChain(err) {
			return nil
		}
		if usage := asUsage(fallback.Err); usage != nil {
			copy := *usage
			copy.Cause = fallback.Explanation() + "\n" + usage.Cause
			return &copy
		}
		return nil
	}
	var usage *ui.UsageError
	if errors.As(err, &usage) {
		return usage
	}
	var settings *config.Failure
	if errors.As(err, &settings) {
		cause := settings.Problem
		if settings.Where != "" {
			cause = settings.Where + "\n" + settings.Problem
		}
		var rows [][2]string
		if settings.Action != "" {
			rows = append(rows, [2]string{"", settings.Action})
		}
		return ui.CommandFailed(settings.Headline, cause, rows...)
	}
	var projectFile *project.FileError
	if errors.As(err, &projectFile) {
		return ui.CommandFailed("Could not read "+project.File, projectFile.Cause)
	}
	// Only the loop's final review looks for a task's commits; `coop tasks done` draws its own retry.
	var commits *tasks.PendingReviewCommitsError
	if errors.As(err, &commits) && !errors.Is(err, ui.ErrReported) {
		return ui.CommandFailed("Final review cannot continue", commits.Cause(),
			[2]string{"", commits.Remedy() + ", then run the loop again."})
	}
	var unrecorded *tasks.UnrecordedCompletionError
	if errors.As(err, &unrecorded) && !errors.Is(err, ui.ErrReported) {
		return ui.CommandFailed("Final review cannot continue", unrecorded.Cause(),
			[2]string{"", unrecorded.Remedy() + ", then run the loop again."})
	}
	var policy box.UnreadableCoopignore
	if errors.As(err, &policy) {
		headline, reason, fix := unreadableCoopignoreBlock(policy, "")
		return ui.CommandFailed(headline, reason, [2]string{"", fix})
	}
	var uncovered *box.UncoveredSpellings
	if errors.As(err, &uncovered) {
		headline, reason, fix := uncoveredSpellingsBlock(uncovered.Paths, "the box", "the box")
		return ui.CommandFailed(headline, reason, [2]string{"", fix})
	}
	return nil
}

func singleErrorChain(err error) bool {
	for err != nil {
		if joined, ok := err.(interface{ Unwrap() []error }); ok {
			children := joined.Unwrap()
			if len(children) != 1 {
				return false
			}
			err = children[0]
		} else {
			err = errors.Unwrap(err)
		}
	}
	return true
}

// uncoveredSpellingsBlock is a launch refusing hidden files the box or a service (who: "the box",
// "your services"; one: "the box", "a service") could read under another letter case. A box can
// name files in the checkout, so the names are escaped.
func uncoveredSpellingsBlock(paths []string, who, one string) (headline, reason, fix string) {
	names := make([]string, len(paths))
	for i, path := range paths {
		names[i] = ui.SafeInline(path)
	}
	headline = "co:op cannot hide " + names[0] + " from " + who
	if len(names) > 1 {
		headline = fmt.Sprintf("co:op cannot hide %d files from %s", len(names), who)
	}
	listed := strings.Join(names, ", ")
	if len(names) > 3 {
		listed = strings.Join(names[:3], ", ") + fmt.Sprintf(" and %d more files", len(names)-3)
	}
	reason = "This disk ignores letter case, so " + one + " could open " + listed +
		" under another spelling and read the real file. co:op covers every spelling of a hidden name only for names of up to 11 letters, and only so many in one launch."
	fix = "Run 'coop approve --case-exposure' to review and remember access to these files with mount protection, or move them into a hidden folder. COOP_ALLOW_CASE_EXPOSED_SECRETS=1 accepts exposure for one run."
	for _, path := range paths {
		if box.IsCoopignoreName(filepath.Base(path)) {
			fix = "Policy files cannot receive a file-access approval. Move nearby secret files into a hidden folder to reduce the number of case covers needed."
			break
		}
	}
	return headline, reason, fix
}

// helpPath is the command path a help request is ABOUT: the leading plain words of argv, stopping
// at the first option, at `--` (everything after it belongs to the agent), and at two words deep —
// past a family and its subcommand, the rest is arguments, not a deeper page. fork is the one
// family that takes a third word: its commands sit AFTER the fork name (`coop fork myfork acp`).
func helpPath(argv []string) []string {
	depth := 2
	switch {
	case len(argv) > 0 && argv[0] == "fork":
		depth = 3
	case len(argv) > 0 && argv[0] == "credentials":
		// credentials names an agent AND an account before its verb: `coop help credentials codex
		// personal rm` is four words, and the last one is what picks the page.
		depth = 4
	}
	var path []string
	for _, arg := range argv {
		if len(path) == depth || arg == "--" || arg == "help" || strings.HasPrefix(arg, "-") {
			break
		}
		path = append(path, arg)
	}
	return path
}

// projectCommands are the commands that work on the project they are run in. The others (login,
// usage, doctor, update, prompt…) are about this computer and say nothing of where they ran.
var projectCommands = []string{"run", "shell", "acp", "fork", "tasks", "backlog", "loop", "stop", "up", "down", "init", "approve", "net", "sign", "build", "status", "context", "uses", "lfs"}

// detachedWorkerReexec identifies the private child form before ordinary process housekeeping.
// Its parent already ran that housekeeping, while the child must not change anything before it
// confirms that the fork's lifecycle record names it (forkspace.ConfirmWorker).
func detachedWorkerReexec(argv []string) bool {
	return len(argv) >= 2 && argv[0] == "fork" && slices.Contains(argv[1:], "--_detached")
}

func (a *app) dispatch(argv []string) (int, error) {
	sub, rest := argv[0], argv[1:]
	// A detached fork worker changes nothing before it confirms itself, and its parent has
	// already recorded the project.
	if a.cfg != nil && !detachedWorkerReexec(argv) && (slices.Contains(projectCommands, sub) || isTargetHead(sub)) {
		box.RememberProject(a.cfg.RepoOverride)
	}
	// Finding an interrupted checkout must work with a stopped runtime
	// or a broken project file.
	if sub == "shell" && len(rest) == 1 && rest[0] == "--list-checkouts" {
		return a.listCheckouts()
	}
	if sub == "shell" && len(rest) > 0 && rest[0] == "--discard-checkout" {
		if len(rest) != 2 && (len(rest) != 3 || !ui.HasYes(rest[2:])) {
			return 2, &ui.UsageError{
				Headline: "Choose one saved checkout to discard",
				Rows:     [][2]string{{"Usage:", "coop shell --discard-checkout ID [--yes]"}, {"List checkouts:", "coop shell --list-checkouts"}},
			}
		}
		repo, err := box.ResolveRepo(a.cfg.RepoOverride)
		if err != nil {
			return 1, err
		}
		moved, err := box.DiscardSavedCheckout(repo, rest[1], func(offered bool) error {
			fmt.Fprintf(os.Stderr, "This permanently deletes checkout %s and all its unpublished files, commits and stashes.\n", rest[1])
			if offered {
				fmt.Fprintln(os.Stderr, "It also deletes the commits co:op saved from it in your project's Git. If your branch does not have them yet, apply them first: coop shell --list-checkouts shows how.")
			}
			return ui.DestroyGate("Continue", ui.HasYes(rest[2:]))
		})
		if err != nil {
			if errors.Is(err, ui.ErrCancelled) {
				return 1, errors.New("cancelled. The checkout was kept")
			}
			return ui.DeclineExit(err), err
		}
		for _, ref := range moved {
			fmt.Fprintf(os.Stderr, "Kept %s in your project's Git: it points to other commits now. To remove it, run in the project: git update-ref -d %s\n", ref, ref)
		}
		return 0, nil
	}
	// These commands always run a container, so detect the runtime up front (fail fast with the
	// actionable "runtime not found"). The mixed command fork (ls/path are local) and update
	// (--self-only is local) — and every pure-local family detect lazily in their box-running paths
	// (resolveLaunchImage, forkStop, mergeGate, cmdUpdate), so they work with no runtime. loop detects
	// after its usage and config validation (cmdLoop), so a bad flag, target, or loop.yaml is
	// reported as such rather than as a missing runtime. build checks them itself, since whether it
	// needs a project at all depends on its mode (cmdBuild), and login and doctor after their
	// arguments, since signing in to an inference server starts no box.
	switch sub {
	case "run", "shell", "acp", "up", "down":
		switch sub {
		case "up": // a project service may mount the project read-write, as a box does
			repo, err := box.ResolveRepo(a.cfg.RepoOverride)
			if err == nil {
				err = box.CheckCoopFolders(a.cfg, repo)
			}
			if err != nil {
				return -1, err
			}
		case "down":
		default: // each of the others starts a box on the project
			if _, err := box.ResolveBoxRepo(a.cfg); err != nil {
				return -1, err
			}
		}
		// An editor session reads the project's file itself. A child that would run the project's box
		// stops at a broken one (resolveLaunchImage), and its supervisor and a child that holds prompts are
		// what keep the editor told about it.
		if sub != "acp" {
			if _, _, err := loadProject(a.cfg.RepoOverride); err != nil {
				return -1, err
			}
		}
		if err := a.ensureRuntime(); err != nil {
			return -1, err
		}
	}
	if sub == "shell" && len(rest) > 0 && rest[0] == "--publish-checkout" {
		return a.publishCheckout(rest[1:])
	}
	switch sub {
	case "__desktop-fork-commit":
		if len(rest) != 2 {
			return 2, &ui.UsageError{Headline: "Choose a fork and a commit to inspect"}
		}
		return a.forkctl().ReadForkObject(rest[0], "commit", rest[1])
	case "__desktop-fork-write":
		if len(rest) != 3 {
			return 1, errors.New("expected a fork, path and operation")
		}
		repo, err := box.ResolveRepo(a.cfg.RepoOverride)
		if err != nil {
			return 1, err
		}
		if err := forkctl.HoldDesktopFork(repo, rest[0], rest[1], rest[2], os.Stdin, os.Stdout); err != nil {
			return 1, err
		}
		return 0, nil
	case "__desktop-loadout":
		return a.cmdDesktopLoadout(rest)
	case "__desktop-approval-files":
		return a.cmdDesktopApprovalFiles(rest)
	case "__desktop-saved-changes":
		return a.cmdDesktopSavedChanges(rest)
	case "__desktop-login":
		return a.cmdDesktopLogin(rest, os.Stdin)
	case "__desktop-mcp":
		return a.cmdDesktopMCP(rest, os.Stdin)
	case "__desktop-presets":
		return a.cmdDesktopPresets(rest, os.Stdin)
	case "__desktop-skills":
		return a.cmdDesktopSkills(rest, os.Stdin)
	case "__desktop-ssh":
		return a.cmdDesktopSSH(rest, os.Stdin)
	case "__desktop-secrets":
		return a.cmdDesktopSecrets(rest, os.Stdin)
	case "__desktop-project":
		return a.cmdDesktopProject(rest, os.Stdin)
	case "__desktop-status":
		if len(rest) == 1 && rest[0] == "--storage" {
			ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
			defer cancel()
			return 0, json.NewEncoder(os.Stdout).Encode(box.ScanSessionStorage(ctx, box.KnownProjectPaths(), false))
		}
		if len(rest) == 1 && rest[0] == "--projects" {
			return 0, json.NewEncoder(os.Stdout).Encode(box.KnownProjectPaths())
		}
		if len(rest) > 1 && rest[0] == "--provider-hosts" {
			access, bundles, err := a.netCheckPolicy()
			if err != nil {
				return 1, err
			}
			return 0, json.NewEncoder(os.Stdout).Encode(desktopProviderHosts(access, bundles, rest[1:]))
		}
		desktop := &app{cfg: a.cfg, argv: a.argv, rt: a.rt, rtSet: a.rtSet, desktopStatus: true}
		return desktop.cmdStatus(rest)
	case "__desktop-checkout-status":
		repo, err := box.ResolveRepo(a.cfg.RepoOverride)
		if err != nil {
			return 1, err
		}
		doc, err := checkoutStatus(repo)
		if err != nil {
			return 1, err
		}
		return 0, json.NewEncoder(os.Stdout).Encode(doc)
	case "__desktop-commit-message":
		return a.desktopCommitMessage(os.Stdin, os.Stdout)
	case "run":
		return a.cmdRun(rest)
	case "shell":
		return a.cmdShell(rest)
	case "login":
		return a.cmdLogin(rest)
	case "credentials":
		return a.cmdCredentials(rest)
	case "presets":
		return a.cmdPresets(rest)
	case "models":
		return a.cmdModels(rest)
	case "usage":
		return a.cmdUsage(rest)
	case "status": // a program's read of this project: tasks, forks, running boxes, branch, network
		return a.cmdStatus(rest)
	case "acp":
		return a.cmdACP(rest)
	case "fork":
		return a.cmdFork(rest)
	case "tasks":
		return a.cmdTasks(rest)
	case "context":
		return a.cmdContext(rest)
	case "backlog":
		return a.cmdBacklog(rest)
	case "loop":
		return a.cmdLoop(rest)
	case "stop": // host-local: end one running box, named by its coop status --json id
		return a.cmdStop(rest)
	case "up":
		return a.cmdUp(rest)
	case "down":
		return a.cmdDown(rest)
	case "uses":
		return a.cmdUses(rest)
	case "lfs": // host-local: a release is answered at a terminal or by --digest --yes
		return a.cmdLFS(rest)
	case "init":
		return a.cmdInit(rest)
	case "doctor":
		return a.cmdDoctor(rest)
	case "approve": // host-local: the one project access writer, answered at a terminal or by --digest --yes
		return a.cmdApprove(rest)
	case "net": // host-wide: restricted networking setup (no project needed)
		return a.cmdNet(rest)
	case "secrets": // host-wide saved secrets (no project needed); find scans this project
		return a.cmdSecrets(rest)
	case "mcp": // host-wide: which projects get each shared MCP server (no project needed)
		return a.cmdMCP(rest)
	case "setup": // host-wide: optional machine setup (no project needed)
		return a.cmdSetup(rest)
	case "eval": // compare a preset/loop/build change before and after (no project needed)
		return a.cmdEval(rest)
	case "build":
		return a.cmdBuild(rest)
	case "update":
		return a.cmdUpdate(rest)
	case "sign": // host-local: re-sign the unpushed range with your host key (no box)
		return a.cmdSign(rest)
	case "prompt": // pure-local: a one-line status for a shell prompt / tmux (no git per fork, no docker)
		return a.cmdPrompt(rest)
	case "sessions": // host-local: the owner-private remote session controller
		return a.cmdSessions(rest)
	case "completion": // pure-local: print a shell completion script
		return cmdCompletion(rest)
	case "__complete": // hidden: dynamic completion candidates for the shell scripts
		return a.cmdComplete(rest, false)
	case "__complete-zsh": // hidden: the same, with the task titles zsh lists beside the ids
		return a.cmdComplete(rest, true)
	default:
		// An option where the command belongs is refused as an option: "Unknown command" would
		// send the reader looking for a command they never typed.
		if strings.HasPrefix(sub, "-") {
			return 2, ui.UnknownOptionAmong(sub, "coop", []string{"--help", "--version"})
		}
		if isTargetHead(sub) { // coop claude|claude:opus|… — run the agent target
			return a.launchAgent(sub, rest)
		}
		// coop <preset> — a bare word that names a preset runs it interactively (its lead is
		// the agent). The command switch above runs FIRST, so a command name is never shadowed
		// by a same-named preset.
		if p, ok, perr := a.presetNamed(sub); ok {
			if perr != nil {
				return refusalExit(perr), perr // the preset exists but is broken — surface the load error
			}
			box.RememberProject(a.cfg.RepoOverride)
			return a.launchPreset(p, rest)
		}
		// Don't ship an unrecognized command to the box to exec and fail with a cryptic
		// "not found" after a slow toolchain spin-up — a typo'd subcommand should fail
		// fast here. Raw box commands are explicit (`coop run -- <cmd>`).
		return 2, unknownCommandErr(argv[:1], false)
	}
}

// tasksHost builds the real tasks.Host: the live-board driver the `coop tasks` verb family needs
// but cannot own itself (see internal/tasks's Host doc) — cli-wide, not task-specific.
func tasksHost() tasks.Host {
	return tasks.Host{RunWatchLoop: runWatchLoop}
}

// cmdTasks and cmdBacklog are thin `*app` shims: internal/tasks owns the folder-mode verb family
// as plain functions (it has no `*app` of its own to be a method on), so cli's dispatch table calls
// through these rather than the package directly.
func (a *app) cmdTasks(args []string) (int, error) {
	return tasks.CmdTasks(tasksHost(), a.cfg, args)
}

func (a *app) cmdBacklog(args []string) (int, error) {
	return tasks.CmdBacklog(a.cfg, args)
}

// topLevelCommands is coop's own subcommands: the correction candidates for a mistyped one, the
// completion menu, and the manual's coverage list. Keep in sync with the dispatch switch above.
var topLevelCommands = []string{
	"run", "shell", "login", "credentials", "presets", "models", "usage", "acp", "fork", "tasks", "context", "backlog",
	"loop", "stop", "up", "down", "uses", "lfs", "init", "doctor", "approve", "net", "secrets", "mcp", "eval", "sign", "build", "update", "setup", "completion", "prompt", "status", "sessions", "help", "version",
}

// helpForPath prints the page for one command PATH, so `coop help tasks add` and
// `coop tasks add --help` reach the SAME page: fork's family help, run's page, a static
// commandHelp entry, a registered agent's page (its own CLI stays behind `coop <agent> -- --help`),
// a preset's recipe, or the approved unknown-command refusal. Resolution order is built-in command,
// then registered agent, then preset — so a preset can never shadow a command someone typed.
// asHelp marks a `coop help …` spelling, whose correction must stay a help command.
func helpForPath(path []string, cfg *config.Config, asHelp bool) (int, error) {
	if len(path) == 0 {
		printHelp(cfg)
		return 0, nil
	}
	cmd := path[0]
	// A subcommand is checked against its family's OWN verb list first: a typo'd leaf is an error,
	// never a silent fallback to the family page it isn't part of. A verb with its own page — the
	// `net` family's leaves — is keyed by the full path, so `coop help net blocked` and
	// `coop net blocked --help` reach the same one page.
	if len(path) > 1 {
		if verbs, closed := familyVerbs(cmd); closed && !slices.Contains(verbs, path[1]) {
			guess, _ := nearestCommand(path[1], verbs)
			return 2, ui.UnknownCommandPath(path[:2], guess, asHelp)
		}
		// A leaf with its own page answers for itself. Leaf pages register under the FULL path
		// ("sessions connect"), in the same commandHelp map as their family, so the manual and
		// `coop help <family> <leaf>` can never disagree about which page a leaf has.
		if leaf := strings.Join(path, " "); commandHelp[leaf] != "" {
			printHelpPage(commandHelp[leaf])
			return 0, nil
		}
	}
	// A family whose commands carry their own pages registers them under the "<family> <command>"
	// key, so `coop help tasks release` and `coop tasks release --help` reach the leaf page.
	if len(path) > 1 {
		if page := commandHelp[cmd+" "+path[1]]; page != "" {
			printHelpPage(page)
			return 0, nil
		}
	}
	// `coop help credentials codex personal rm` names an agent and an account BETWEEN the family and
	// its command — the spelling a person actually types. The pages are about the SHAPE of that
	// command, so all three resolve to the same page whichever account is named. The agent slot is
	// still checked, as `coop credentials <word>` checks it: a typo is refused, never answered with a page.
	if cmd == "credentials" && len(path) > 1 && !agents.Valid(path[1]) {
		suggestion := ""
		if guess, ok := nearestCommand(path[1], agents.Names()); ok {
			suggestion = "coop credentials " + guess
			if asHelp {
				suggestion = "coop help credentials " + guess
			}
		}
		return 2, ui.UnknownValue("agent", agents.DisplayTarget(path[1]), "coop credentials",
			"Choose "+ui.List(agents.Names(), "or")+".", suggestion)
	}
	if cmd == "credentials" && len(path) > 2 {
		leaf := "credentials account"
		switch path[len(path)-1] {
		case "default":
			leaf = "credentials default"
		case "import", "export":
			leaf = "credentials transfer"
		case "rm":
			leaf = "credentials rm"
		}
		printHelpPage(commandHelp[leaf])
		return 0, nil
	}
	// `coop help fork <name> acp` names a fork BETWEEN the family and its command, so fork's leaf
	// pages also resolve on the last word — `coop help fork myfork acp` is that page, not a fork
	// called "acp".
	if cmd == "fork" && len(path) > 1 {
		if leaf := cmd + " " + path[len(path)-1]; commandHelp[leaf] != "" {
			printHelpPage(commandHelp[leaf])
			return 0, nil
		}
	}
	switch {
	case cmd == "fork":
		// `coop fork myfork --help` is the launch contract for THAT fork; `coop help fork` the family.
		// A near miss of a fork command is refused as `coop fork <word>` refuses it, never shown as
		// the page of a fork by that name.
		name := ""
		if len(path) > 1 {
			name = path[1]
			if verb, ok := forkVerbTypo(cfg, path[1:]); ok {
				if asHelp {
					return 2, ui.UnknownCommandPath(path[:2], verb, true)
				}
				return 2, forkVerbTypoErr(name, verb)
			}
		}
		code, _ := forkHelp(name)
		return code, nil
	case cmd == "run":
		printHelpPage(runHelp) // self-contained: the page closes with its own `coop help net` pointer
		return 0, nil
	case cmd == "help":
		// `coop help help` — help IS the top-level reference, so print it (not a broken pointer
		// to `coop help --help`, which these have no underlying CLI for).
		printHelp(cfg)
		return 0, nil
	case commandHelp[cmd] != "":
		printHelpPage(commandHelp[cmd])
		return 0, nil
	}
	// `coop help claude`, `coop claude:opus/high@work --help` — coop's OWN page for that provider:
	// the flags it reads before `--`, and where its models and accounts live.
	if isTargetHead(cmd) {
		if t, err := agents.ParseTarget(cmd); err == nil {
			printHelpPage(agentHelp(t.Provider))
			return 0, nil
		}
	}
	// Anything runnable as `coop <preset>` is explainable as `coop help <preset>`: same roots and
	// repo-over-global precedence as execution, files only — no runtime, no box.
	if code, ok := helpForPreset(cmd, cfg); ok {
		return code, nil
	}
	// `coop help presets` promises that `coop help <name>` explains a preset, so a name that is no
	// command, agent or preset, and no near miss of one, also says where the presets are listed.
	guess := nearestTopLevel(cmd)
	refusal := ui.UnknownCommandPath(path[:1], guess, asHelp)
	if guess == "" {
		refusal.Rows = append(refusal.Rows, [2]string{"See your presets:", "coop presets"})
	}
	return 2, refusal
}

// familyVerbs returns a command family's real subcommand list — from the family's OWN registry,
// never a second copy — and whether that family is closed. An OPEN family (fork takes a fork name,
// credentials an account, presets a preset name) reports false: its second word is a value, and
// rejecting it as a mistyped verb would refuse a legitimate name.
func familyVerbs(cmd string) ([]string, bool) {
	switch cmd {
	case "tasks":
		return tasks.TasksVerbs, true
	case "backlog":
		return tasks.BacklogVerbs, true
	case "net":
		return netCommands, true
	case "setup":
		return setupCommands, true
	case "secrets":
		return secretsCommands, true
	case "mcp":
		return mcpCommands, true
	case "eval":
		return evalCommands, true
	case "sessions":
		return sessionCommands, true
	case "uses":
		return usesCommands, true
	case "lfs":
		return lfsCommands, true
	}
	return nil, false
}

// unknownCommandErr refuses a top-level command coop doesn't have, naming the FULL rejected
// command (a bare token would read like a rejected shell command) and correcting a likely typo
// against coop's commands and registered agents.
func unknownCommandErr(path []string, asHelp bool) error {
	return ui.UnknownCommandPath(path, nearestTopLevel(path[len(path)-1]), asHelp)
}

// nearestTopLevel is the command or registered agent a mistyped top-level word most likely meant,
// or "" when none is close.
func nearestTopLevel(word string) string {
	guess, _ := nearestCommand(word, append(append([]string{}, topLevelCommands...), agents.Names()...))
	return guess
}
