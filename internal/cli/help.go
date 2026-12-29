package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/scaffold"
	"github.com/AndrewDryga/coop/internal/ui"
)

// helpRequested reports whether args contains -h or --help.
func helpRequested(args []string) bool {
	for _, a := range args {
		if a == "--" {
			return false // everything after -- is passthrough to the agent, not a request for coop's help
		}
		if a == "-h" || a == "--help" {
			return true
		}
	}
	return false
}

// helpAsked reports whether argv asks for Coop's page for its command: -h or --help among the words
// Coop reads, or help as the second word. coop run reads only the options before its command, so
// `coop run ls --help` runs ls --help.
func helpAsked(argv []string) bool {
	args := argv[1:]
	if argv[0] == "run" {
		args = args[:runCommandStart(args)]
	}
	return helpRequested(args) || (len(argv) > 1 && argv[1] == "help")
}

func printHelp(cfg *config.Config) { fmt.Print(helpText(cfg)) }

// groupHelp prints a command group's focused help (its commandHelp entry) and returns exit
// 0 — the response to a bare `coop <group>` with no subcommand. A group must never answer a
// missing subcommand with an `unknown <group> command ""` error; that path is for a *mistyped*
// subcommand. See .agent/kb/rules/bare-subcommand-shows-help.md.
func groupHelp(cmd string) (int, error) {
	if h, ok := commandHelp[cmd]; ok {
		printHelpPage(h)
		return 0, nil
	}
	return 2, ui.UnknownCommand("coop "+cmd, "", "coop help")
}

// helpText renders the top-level command reference: one command per line, grouped, with a
// pointer to per-command help. Flags, sub-verbs, and examples live in `coop <cmd> --help`
// and docs/cli.md, so this stays a clean, scannable overview.
func helpText(cfg *config.Config) string { return renderHelp(cfg, false) }

// renderHelp renders the top-level command menu. ref=true is the DETERMINISTIC reference form for
// docs/`coop help --all`: forced no-color, no state-aware GET STARTED block, and the generic
// service rows with no per-project names or dimming — so the output is identical on every machine
// (gendocs -check depends on it) and never reads cfg, which may be nil. ref=false is the live,
// state-aware terminal view.
func renderHelp(cfg *config.Config, ref bool) string {
	p := ui.For(os.Stdout) // help is a stdout view — gate color on stdout so a pipe stays clean
	if ref {
		p = ui.Palette{} // forced plain: the reference must be byte-identical regardless of the terminal
	}
	return renderMenu(p, cfg, ref)
}

// renderMenu is renderHelp with its palette supplied, so a test can prove both what a terminal
// shows (the dimmed rows) and what a pipe does (the same columns, no escapes).
func renderMenu(p ui.Palette, cfg *config.Config, ref bool) string {
	var b strings.Builder
	// A group heading is an UPPERCASE name plus one short explanation after a colon; only the
	// name is bold, so the explanation reads as ordinary prose. Where it helps a newcomer find the
	// feature, the explanation NAMES the file or directory the commands act on.
	group := func(name, about string) { fmt.Fprintf(&b, "\n%s: %s\n", p.Bold(name), about) }
	// row keeps a column gap even when a command is long, so a description never glues to it.
	// Width is counted in runes, not bytes, so a command with a "…" doesn't shift its column.
	pad := func(cmd string) string {
		gap := 34 - utf8.RuneCountInString(cmd)
		if gap < 2 {
			gap = 2
		}
		return cmd + strings.Repeat(" ", gap)
	}
	row := func(cmd, desc string) { fmt.Fprintf(&b, "  %s%s\n", pad(cmd), desc) }
	// note is a sentence that belongs to the group above it rather than to one command, set off by a
	// blank line and starting at the command column so it reads as part of the group, not a row.
	note := func(text string) { fmt.Fprintf(&b, "\n  %s\n", text) }
	// dimRow is row for a command with nothing to act on in this project yet (`coop up` with no
	// services): the WHOLE line recedes, so the available next action beside it stands out. The gap
	// is computed on plain text and dimmed after, so the column still aligns — and Dim is a no-op
	// when color is off, so a pipe keeps the same text.
	dimRow := func(cmd, desc string) { fmt.Fprintf(&b, "  %s\n", p.Dim(pad(cmd)+desc)) }

	providers := make([]string, 0, len(agents.Names()))
	for _, name := range agents.Names() {
		providers = append(providers, titleName(name))
	}
	if ref { // the reference omits the build version — its bytes must not depend on the tag/commit
		fmt.Fprintf(&b, "%s: run coding agents in an isolated box for your project.\n", p.Bold("coop"))
	} else {
		fmt.Fprintf(&b, "%s %s: run coding agents in an isolated box for your project.\n", p.Bold("coop"), resolveVersion())
	}
	// One blank line separates who this is from the usage contract; the GET STARTED
	// block and every group below keep their own spacing.
	fmt.Fprint(&b, "\nUsage: coop <command> [<args>...]\n")
	// A newcomer with no usable account gets the two commands that start the day, in order. Pure-local
	// check (no runtime), so `coop help` still works before Docker exists — same state-aware style as
	// the service rows below.
	if !ref && !anyAgentSignedIn(cfg) {
		group("GET STARTED", "sign in, then start an agent")
		row("coop login <agent>", "sign in to your agent")
		row("coop <agent>", "start your agent")
	}

	group("THE BOX", "an isolated environment for running commands in this project")
	row("coop run -- <command>", "run a command in the box")
	row("coop shell", "open a shell in the box")

	group("RUN AGENTS", "work with a coding agent or a team of agents")
	// One row per registered agent: the command itself, never a placeholder for it.
	for i, name := range agents.Names() {
		row("coop "+name, "start "+providers[i])
	}
	row("coop <preset>", "run agents together using a preset")
	row("coop <target> --peer <target>...", "start with read-only peer agents")
	// A newcomer meets the word "target" here, in rows that all use it. Saying what it is once, with
	// one example of the longest form, is shorter than rows that each explain it. A preset is not a
	// target: a row that takes either says <target|preset>.
	note("A target is an agent, optionally with a model, effort and account:\n  codex:gpt-6-astra/xhigh@work")

	group("ACCOUNTS, MODELS & PRESETS", "choose the accounts and models your agents use")
	row("coop login <agent>", "sign in to an agent")
	row("coop credentials [<agent>]", "show your signed-in accounts")
	row("coop models [<agent>]", "show available models")
	row("coop usage [<agent>]", "show limits and a 30-day API estimate")
	row("coop presets [<name>]", "show your presets")

	group("TASKS", "each task is a folder in .agent/tasks/")
	row("coop tasks ls", "show tasks grouped by status")
	row("coop tasks watch", "follow task progress")
	row("coop tasks add \"<title>\"", "add a task")
	row("coop tasks decisions", "show tasks waiting for your decision")
	row("coop backlog", "save ideas for later")
	row("coop context [<path>...]", "show instructions and docs for your files")

	group("LOOPS", "work through tasks automatically; configure the steps in .agent/loop.yaml")
	row("coop loop [<target|preset>]", "run agents until the queue is done")
	row("coop stop <id>", "stop one running box")

	group("EVALUATIONS", "check whether a model, preset or loop change helped")
	row("coop eval", "run repeatable checks and compare results")

	group("FORKS", "work in separate project copies, then review and merge the changes")
	row("coop fork <name> <target|preset>", "start an agent in a new fork")
	row("coop fork ls", "show this project's forks")
	row("coop fork review <name>", "review a fork's changes")
	row("coop fork merge <name>", "merge a fork's changes into this branch")
	row("coop fork merge --all", "merge all forks into this branch")
	row("coop fork logs [<name>]", "show loop logs for one or all forks")
	row("coop fork rm <name>", "delete a fork")
	row("coop fork stop <name>", "stop a fork's background loop")
	row("coop fork open <name>", "open a fork in your editor")
	row("coop fork path <name>", "print a fork's directory path")

	// The section NAMES this project's services and Compose file, so a newcomer knows what `coop up`
	// would start and where to add more. With no services to act on, the up/down pair is dimmed and
	// only the setup row stays bright. Repo resolution is best-effort: help runs anywhere, and an
	// unreadable configuration keeps the generic explanation rather than claiming there are none.
	compose, services, known := projectServices(cfg, ref)
	if len(services) > 0 {
		group("SERVICES", ui.List(services, "and")+", defined in "+compose)
	} else {
		group("SERVICES", "databases and other services defined in "+compose)
	}
	row("coop init --services", "choose services to add")
	serviceRow := row
	if !ref && known && len(services) == 0 {
		serviceRow = dimRow
	}
	serviceRow("coop up", "start services")
	serviceRow("coop down", "stop services")

	group("SECURITY & ISOLATION", "control access, check isolation, and protect secrets")
	row("coop doctor", "check that the box's isolation works")
	row("coop approve", "review and approve requested project access")
	row("coop lfs", "review Git LFS files kept out of the box")
	row("coop net", "manage this project's network access")
	row("coop secrets", "let boxes use API secrets they never see")
	row("coop secrets find", "check project files for exposed secrets")
	row("coop mcp", "choose which projects get your MCP servers")
	row("coop sign", "sign unpushed commits with your host key")

	group("SETUP & MAINTENANCE", "set up projects and manage co:op on this machine")
	row("coop init", "set up co:op in this project")
	row("coop build", "rebuild the box")
	row("coop update", "update co:op and the box")
	row("coop setup", "set up optional protection on this machine")
	row("coop version", "show the installed co:op version")

	group("INTEGRATIONS", "use co:op with other tools and your shell")
	row("coop help acp", "connect co:op to your editor")
	row("coop help sessions", "let other apps start and manage agents")
	row("coop help prompt", "add co:op status to the shell prompt or tmux")
	row("coop help status", "read this project's state from a program")
	row("coop help completion", "enable tab completion in Bash or Zsh")

	// The closing actions belong to no section, so they start at column zero.
	fmt.Fprint(&b, "\nHelp and examples: coop help <command>\nFull reference:    coop help --all\nDocumentation:     https://coop.dryga.com/docs.html\n")
	return b.String()
}

// projectServices reads what the SERVICES section may state as fact: this project's Compose path
// (the configured one, else the default) and the service names declared in it. known=false means
// coop could not read a service list — no project, or a file it cannot read or parse — and the
// section must then keep its generic explanation and undimmed rows rather than treat unknown as
// "none". The reference form ignores the machine entirely, so its bytes are the same everywhere.
func projectServices(cfg *config.Config, ref bool) (compose string, services []string, known bool) {
	if ref {
		return project.DefaultCompose, nil, false
	}
	repo, err := box.ResolveRepo(cfg.RepoOverride)
	if err != nil {
		return project.DefaultCompose, nil, false
	}
	compose = project.ComposePath(repo)
	if box.ComposeFileAt(repo, compose) == "" { // no Compose file at all: a project with no services yet
		return compose, nil, true
	}
	names, err := scaffold.ComposeServiceNames(repo, compose)
	return compose, names, err == nil && len(names) > 0
}

// anyAgentSignedIn reports whether any agent has a signed-in default or named credential.
// Pure-local (reads the config dir + env file, no runtime), so `coop help` can key its
// GET STARTED group on it without breaking the runtime-free help path.
func anyAgentSignedIn(cfg *config.Config) bool {
	for _, agent := range agents.Names() {
		// Only a hint: a listing error at worst shows the first-run hint to a signed-in user.
		profiles, _ := box.EffectiveProfiles(cfg, agent)
		for _, p := range profiles {
			if box.ProfileAuthed(cfg, agent, p) {
				return true
			}
		}
	}
	return false
}

// manualOrder is the order the complete reference presents its pages — the menu's own order, so a
// reader who scanned the menu finds each page where they expect it: the box, the agents it runs,
// the accounts and models they use, the work queues, loops and forks, this project's services, the
// security checks, setup, and the integrations last. Every public command is here; one that isn't
// is drift TestManualCoversEveryCommand catches. Presets are resolved BY NAME (`coop help
// frontier`), never added here: the manual's bytes must not depend on the host.
var manualOrder = append(append([]string{"run", "shell"}, agents.Names()...),
	"login", "credentials", "credentials default", "credentials rm", "credentials account", "credentials transfer",
	"models", "usage", "presets init", "presets",
	"tasks", "tasks ls", "tasks add", "tasks claim", "tasks release", "tasks lease",
	"tasks block", "tasks unblock", "tasks park", "tasks done", "tasks reopen", "tasks resume", "tasks edit", "tasks path", "tasks queues",
	"tasks decisions", "tasks lint", "tasks rm", "tasks watch",
	"backlog", "backlog ls", "backlog add", "backlog promote", "backlog rm",
	"context", "loop", "stop",
	"eval", "eval run", "eval runs", "eval inspect", "eval compare", "eval ls", "eval init",
	"fork", "fork acp", "fork ls", "fork review", "fork rework", "fork merge", "fork rm",
	"fork stop", "fork logs", "fork path", "fork open",
	"up", "down", "uses", "lfs",
	"doctor", "approve", "net", "net settings", "net runs", "net inspect", "net check", "net blocked",
	"net watch", "net export", "net forget", "net setup", "net recover",
	"secrets", "secrets find", "secrets ls", "secrets add", "secrets use", "secrets rm", "mcp", "mcp ls", "mcp projects", "sign",
	"init", "build", "update", "setup", "setup apparmor", "version",
	"acp", "sessions", "sessions doctor", "sessions inspect", "sessions check", "sessions quiescence", "sessions compact", "sessions connect", "sessions fleet",
	"prompt", "status", "completion")

// manualPage is one command's page for the manual, in plain text: run and fork have their own
// renderers, a registered agent's page is generated from its adapter, and everything else is its
// commandHelp entry. It returns "" for a command with no page, which the manual refuses.
func manualPage(name string) string {
	switch {
	case name == "run":
		return runHelp
	case name == "fork":
		return forkHelpText("")
	case agents.Valid(name):
		return agentHelp(name)
	}
	return commandHelp[name]
}

// manualSeparator rules off one page from the next in the complete reference.
var manualSeparator = strings.Repeat("=", 78)

// RenderManual is the entire CLI reference as ONE deterministic, plain-text document: the
// reference-form menu, then every command's page in manualOrder, each behind the same separator.
// It's the single source shared by `coop help --all`, docs/cli.md, and site/llms.txt — so terminal,
// docs, and the offline reference are provably identical (tools/gendocs -check enforces it). Plain
// (ui.Palette{}) and state-free, so its bytes never depend on the terminal, this project's Compose
// file, the config paths, or which accounts are signed in. Contributor build/test guidance is NOT
// here: it lives in CONTRIBUTING.md, where a contributor looks, not in the user's command reference.
func RenderManual() string {
	var b strings.Builder
	b.WriteString(renderHelp(nil, true))
	for _, name := range manualOrder {
		page := manualPage(name)
		if page == "" {
			continue // covered by TestManualCoversEveryCommand; never a silent hole at runtime
		}
		b.WriteString("\n" + manualSeparator + "\n\n" + page + "\n")
	}
	return b.String()
}

// networkOptionRows is the one description of the network flags every launch takes: run, shell,
// each agent, acp, fork, fork acp and loop. A page embeds it rather than re-wording it. Its
// description column is 25, the width these rows need; a row sharing their block pads to it.
// --egress-rules adds the file's rules to what the run already has, so it never says "load".
const networkOptionRows = `  --egress <mode>        network access: filtered (default), open or offline
  --allow-domain <host>  allow TLS to this exact host on port 443; repeatable
  --egress-rules <path>  add the network rules in this file`

// sshOptionRow is the one description of --ssh, in the network rows' column. Only run, shell and
// each agent take it: a loop, an editor session or a fork has nobody to answer its question.
const sshOptionRow = `  --ssh <host>[:<port>]  let ssh sign in to this host with a key from your
                         SSH agent, after you confirm; repeatable`

// peerOptionRow is the one description of --peer, in the network rows' column. A peer is a target
// without @account (resolvePeerTargets refuses one): peers share the run's accounts.
const peerOptionRow = `  --peer <target>        start a read-only peer agent (no @account); repeatable`

// acpLabelOptionRow is the one description of --label, for coop acp and a fork's.
const acpLabelOptionRow = `  --label <text>         name this editor session (1 to 40 characters); coop
                         status --json shows it on each of its boxes`

// networkModeRows explains the --egress values on the pages that start a plain box.
const networkModeRows = `  filtered  allow only what approved network rules permit (default)
  open      allow unrestricted network access
  offline   block network access`

// runHelp is `coop run`'s page. It is not in commandHelp: run's help check must stop where its box
// command starts, so `coop run ls --help` runs ls --help. helpAsked, cmdRun and helpForPath honor
// that and print it directly.
const runHelp = `coop run: run a command in the box

Usage:
  coop run [<options>] -- <command> [<args>...]

OPTIONS
` + networkOptionRows + `
` + sshOptionRow + `
  --resume-checkout KEY  continue a stopped private Git operation here

  Put co:op options before --. Everything after it belongs to your command.
  Without --, co:op options end where your command starts.

EXAMPLES
  coop run -- npm test
  coop run --egress open -- curl https://example.com
  coop run --egress offline -- git status

NETWORK ACCESS
` + networkModeRows + `

  Without --egress, the box is filtered unless the project's network
  setting or COOP_EGRESS chooses another mode. With --egress open or
  offline, the project's network rules do not apply to that run.

RULES FILE
  The file uses an egress_rules key, like box.egress_rules in
  .agent/project.yaml:

    egress_rules:
      - to: {domain: "docs.example.com"}
        protocol: tls
        ports: [443]

  Keep the file outside the project, where the agent cannot edit it.
  co:op refuses a file inside the project.

For more details see:
  coop help net`

// agentHelp is `coop help <agent>` — how to run THAT agent, in its own words: the command a
// person types, five examples, the coop flags read before a `--`, and where its models and
// accounts live. It documents coop's OWN flags; the agent's own help is `coop <agent> -- --help`.
// Every line is generated from the adapter (name, effort support), so a new
// agent gets its page for free and none of them advertises a flag it refuses — see
// .agent/kb/rules/agents-are-one-file.md. Orchestration lives in `coop help presets`, the
// target grammar in `coop help models`; neither is restated here.
func agentHelp(name string) string {
	ag, ok := agents.Get(name)
	if !ok {
		return ""
	}
	title := titleName(name)
	target := name + "[:<model>]"
	example := name + ":" + ag.ExampleModel()
	account := example + "@work"
	if agents.SupportsEffort(ag) {
		target += "[/<effort>]"
		account = example + "/high@work"
	}

	var b strings.Builder
	fmt.Fprintf(&b, "coop %s: run %s in the box\n\n", name, title)
	usage := fmt.Sprintf("  coop %s[@<account>] [<options>]", target)
	if passthrough := fmt.Sprintf(" [-- <%s-args>...]", name); len(usage)+len(passthrough) <= 80 {
		usage += passthrough
	} else {
		usage += "\n      " + passthrough[1:]
	}
	fmt.Fprintf(&b, "Usage:\n%s\n\n", usage)

	b.WriteString("OPTIONS\n" + peerOptionRow + "\n")
	b.WriteString(helpRowsAt([][2]string{
		{`-p "<prompt>"`, "run one prompt and exit"},
		{"--resume-checkout KEY", "continue work in a stopped private checkout"},
		{"--", "pass all remaining arguments directly to " + title},
	}, 25))
	b.WriteString("\nNETWORK OPTIONS\n" + networkOptionRows + "\n" + sshOptionRow + "\n")

	fmt.Fprintf(&b, "\nEXAMPLES\n  coop %s\n  coop %s\n  coop %s\n  coop %s -p \"fix the failing test\"\n  coop %s -- --help\n", name, example, account, name, name)

	b.WriteString("\nMODELS AND ACCOUNTS\n")
	b.WriteString(helpRows([][2]string{
		{"coop models " + name, "list " + title + " models"},
		{"coop credentials " + name, "list " + title + " accounts"},
		{"coop login " + name, "sign in to " + title},
	}, 2))
	b.WriteString("\nFor a guide to using multiple models and providers together:\n  coop help presets")
	return b.String()
}

func labelWidth(rows [][2]string) int {
	w := 0
	for _, row := range rows {
		w = max(w, utf8.RuneCountInString(row[0]))
	}
	return w
}

// helpRows aligns descriptions after the widest plain label and the chosen gap.
func helpRows(rows [][2]string, gap int) string {
	return alignedRows(rows, labelWidth(rows), strings.Repeat(" ", gap))
}

// Keep the approved minimum column even if the generated labels are short.
func helpRowsAt(rows [][2]string, column int) string {
	return alignedRows(rows, max(column-4, labelWidth(rows)), "  ")
}

func alignedRows(rows [][2]string, width int, gap string) string {
	var b strings.Builder
	for _, r := range rows {
		fmt.Fprintf(&b, "  %s%s%s\n", ui.PadRight(r[0], width), gap, r[1])
	}
	return b.String()
}

// commandHelp is the focused text for `coop <cmd> --help`, per subcommand. fork has its
// own richer forkHelp, run has runHelp, and the agents use agentHelp (their own CLI's help is
// `coop <agent> -- --help`). Each value's first line is the synopsis.
var commandHelp = map[string]string{
	"sessions fleet": fleetHelp,
	"sessions": `coop sessions: let other applications start and manage agents

Usage: coop sessions <command>

COMMANDS
  connect     connect this machine to a controller
  doctor      check whether the local service is ready
  inspect     read worker and session diagnostics as JSON
  check       see whether this build can use the session data as it is
  quiescence  inspect queued and running work before a restart
  compact     back up session data and reduce its disk usage
  fleet       run a local fleet controller and submit jobs

CONNECT THIS MACHINE
  coop sessions connect --controller https://controller.example \
    --token-file /path/to/token

  The controller supplies each session's code, context, and execution settings.
  Leave this command running. It starts the local service automatically.

Command options: coop help sessions <command>`,

	"sessions connect": `coop sessions connect: run a worker for a remote controller

Usage: coop sessions connect --controller <https-url> [<options>]

OPTIONS
  --controller <https-url>  controller to trust and connect to
  --token-file <path>       enrollment token (only needed on first connection)
  --state <path>            private worker data directory
  --ca-file <path>          CA bundle for a controller's private TLS certificate

DEFAULT STORAGE
  ~/.local/state/coop/sessions

RUNNING
  The controller supplies each session's code, context, and execution settings.
  No local policy file or worker configuration file is needed.
  co:op exchanges the enrollment token for worker credentials it can renew,
  then removes the token.

  Leave this command running. Connection failures are retried automatically.
  Press Ctrl-C to disconnect and stop the local service it started.
  On restart, use the same controller and state directory, and omit
  --token-file.`,

	"sessions doctor": `coop sessions doctor: check the local session service

Usage:
  coop sessions doctor [<options>]

  The command succeeds when the service responds and is ready for sessions.

OPTIONS
  --socket <path>  check this Unix socket
  --json           print the result as JSON

EXAMPLES
  coop sessions doctor
  coop sessions doctor --socket /path/to/control.sock`,

	"sessions check": `coop sessions check: see whether this build can use the session data as it is

Usage:
  coop sessions check [--state <path>]

OPTIONS
  --state <path>  check this session-data directory

EXAMPLES
  coop sessions check
  coop sessions check --state /var/lib/coop/sessions

BEFORE UPGRADING A WORKER
  Stop the session service, then run this command with the new coop build.
  It reads the session data and changes nothing.

EXIT STATUS
  0  this build uses the data as it is, or a started service holds none yet
  1  the check could not finish: the service is still running, there is no
     session data at the path, or some data can't be read
  2  invalid arguments
  4  this build can't use the data: it is from an older or a newer coop build

DEFAULT SESSION DATA
  ~/.local/state/coop/sessions`,

	"sessions inspect": `coop sessions inspect: read worker and session diagnostics as JSON

Usage:
  coop sessions inspect --section <name> [<options>]
  coop sessions inspect --stdio [--state <path>]

SECTIONS
  health         check readiness, controller polls and supported versions
  capacity       show shared slots and machine resources
  storage        show disk use and why workspaces are kept
  sessions       list sessions, oldest first
  session        show progress and checkpoint history for one session
  services       check one session's project services
  network        show one session's network policy and observed counters
  quiescence     count work that still needs to finish
  compatibility  check a stopped worker's data against this build

OPTIONS
  --section <name>  choose one section above
  --session <id>    required only for session, services and network
  --after <id>      continue sessions from the previous page's next_cursor
  --state <path>    use this worker's private data directory
  --stdio           read one JSON request from standard input instead of flags

EXAMPLES
  coop sessions inspect --section health
  coop sessions inspect --section sessions --state /var/lib/coop/sessions
  echo '{"section":"storage"}' | coop sessions inspect --stdio

Guide: https://coop.dryga.com/session-api.html#worker-diagnostics`,

	"sessions quiescence": `coop sessions quiescence: inspect queued and running work before a restart

Usage:
  coop sessions quiescence [--state <path>] [--json]

  Before restarting a worker, drain new submissions at the controller, then
  run this to see whether queued or running work remains. It reads the
  running service's data, including its write-ahead log, or a stopped
  service's data as it is, and never migrates it. Zero counts still need a
  graceful service shutdown to finish cleanup.

OPTIONS
  --state <path>  read this session-data directory
  --json          print the snapshot as JSON

EXIT STATUS
  0  no queued or running work remains in the session store
  1  the store is unavailable, damaged or uses an unsupported schema
  2  invalid arguments
  3  work remains

DEFAULT SESSION DATA
  ~/.local/state/coop/sessions

Guide: https://coop.dryga.com/session-api.html#restart-and-recovery`,

	"sessions compact": `coop sessions compact: back up session data and reduce its disk usage

Usage:
  coop sessions compact --backup <path> [--state <path>]

OPTIONS
  --backup <path>  save a verified database backup to a new file
  --state <path>   use this session-data directory

EXAMPLES
  coop sessions compact --backup /path/to/session-backup.sqlite

BEFORE RUNNING
  Stop the session service.
  Choose a new backup file outside the session-data directory.
  Its parent directory must already exist.

  The backup contains private session data.

DEFAULT SESSION DATA
  ~/.local/state/coop/sessions`,
	"sign": `coop sign: sign this branch's unpushed commits with your host key

Usage:
  coop sign [--from <ref>]

OPTIONS
  --from <ref>   sign commits after this Git reference

EXAMPLES
  coop sign
  coop sign --from origin/main

HOW IT WORKS
  By default, co:op signs commits after the branch's upstream reference.
  Without an upstream, use --from with the last commit you pushed.

  co:op signs unsigned commits, including merges. It signs their descendants
  again because the parent IDs change. It keeps the order of merge parents,
  all committed files and your working changes. It leaves upstream commits
  alone and stops if signing would remove an embedded tag signature.

  co:op uses your host's Git signing settings.

AUTOMATIC SIGNING
  When commit.gpgsign is enabled, co:op signs commits after ordinary agent runs
  and loop cycles. If that would rewrite a merge, review the branch and run
  coop sign yourself. Fork commits are signed when you merge the fork.`,
	"status": `coop status: print this project's state as JSON for a program

Usage: coop status --json [--watch] [--all-projects]

OPTIONS
  --json          print the state; it is required, because the output is for
                  programs
  --watch         keep running: print the state as one line, then again each
                  time it changes, until stopped
  --all-projects  print every project co:op was run in on this computer, not
                  only this one

  The state is the project's task queues and tasks, its forks, the boxes
  running now and who works in each, its background loop (coop loop -d)
  and how it ended, the branch's unpushed commits, what new
  runs may reach, whether the project's box image has to be built, the
  command a merge runs as the project's checks, and the accounts. Each part
  has the fields of that command's own --json form.
  Account usage is not included, because reading it takes seconds: use
  coop usage --json.

  With --all-projects the state is a list, projects, of each project's own
  state, the most recently used first. With --watch as well, each line is one
  project's state, printed when that project changed. co:op records a project
  when a command works on it there; a fork's folder is not one. COOP_TASKS
  is not used with --all-projects.

EXAMPLES
  coop status --json
  coop status --json --watch
  coop status --json --watch --all-projects

For people: coop tasks, coop fork ls and coop net`,

	"prompt": `coop prompt: print a short project status for your shell or tmux

Usage:
  coop prompt

OUTPUT
  Shows task counts, forks, running fork loops, and an unsigned-commit marker.
  Empty counts are omitted. When there is nothing to show, it prints nothing.

EXAMPLE OUTPUT
  2 todo · 1 in progress · 1 blocked · 3 forks (2 running) · unsigned commit

TMUX
  Add this to ~/.tmux.conf:
  set -g status-right '#(cd "#{pane_current_path}" && coop prompt)'

SHELL PROMPTS
  Run coop prompt from your prompt's custom-command configuration.`,

	"shell": `coop shell: open a shell in the box

Usage:
  coop shell [<options>]

OPTIONS
` + networkOptionRows + `
` + sshOptionRow + `
  --resume-checkout KEY  continue a stopped private Git operation here
  --list-checkouts       find saved checkout keys for this project
  --publish-checkout ID  try again to publish a stopped checkout's work
  --discard-checkout ID  delete a stopped checkout after confirmation
  -y, --yes              skip confirmation with --discard-checkout

EXAMPLES
  coop shell
  coop shell --egress open
  coop shell --egress offline

USING THE SHELL
  The shell opens in your project inside the box.
  Type exit or press Ctrl-D to return to your host.

NETWORK ACCESS
` + networkModeRows + `

  Without --egress, the box is filtered unless the project's network
  setting or COOP_EGRESS chooses another mode. With --egress open or
  offline, the project's network rules do not apply to that run.

For more details see:
  coop help net`,

	"login": `coop login: sign in to an agent

Usage: coop login <agent>[@<account>]
       coop login openrouter[@<account>] | local | <name> [<url>]

AGENTS
  antigravity  claude  codex  grok

EXAMPLES
  coop login claude
  coop login codex@work
  coop login openrouter
  coop login local
  coop login lab https://llm.example.com/v1

INFERENCE SERVERS
  openrouter             OpenRouter; asks for your key; without --model it
                         takes every model OpenRouter lists
  local                  a server on this computer, at
                         http://127.0.0.1:11434/v1; no key
  <name> <url>           your own server: https://<domain>/v1; asks for
                         its key, and an empty answer saves none
  <name>                 sign in again to a server you saved
  --model <alias>=<id>   a model to use; repeat for several
  Start one like an agent: coop openrouter:<model>, coop lab:<model>

ACCOUNTS
  Without @account, signs in to the agent's default account.
  Use a label such as @work to keep a separate login.
  An agent's first account becomes its default, with or without @account.

Show accounts:  coop credentials
Start an agent: coop claude`,

	"usage": `coop usage: show limits and a 30-day API estimate

Usage: coop usage [<agent>[@<account>]] [--json]

  Shows your accounts' limits, then a 30-day estimate (≈$.../30d) of what your
  recorded activity would cost at standard API prices, subscription use
  included. The estimate reads co:op and native CLI history on this computer
  and is not a bill. Add @account, as in coop usage codex@work, to see all
  of that account's limits and the history its estimate reads. --json
  prints the same for a program.

EXAMPLES
  coop usage
  coop usage codex
  coop usage codex@work

PROVIDER REPORTS
  To see the API spend your provider reports, add a billing source for it
  to ~/.config/coop/usage-reports.json. co:op reads no billing API
  until you do. Keep reporting keys in host environment variables, never in
  that file, the project or agents/env.

EXIT STATUS
  0  any usable history, quota or configured report; failures stay visible
  1  no usable history, quota or configured report
  2  invalid agent, account or arguments

Credentials: coop credentials
Guide:       https://coop.dryga.com/usage-reports.html`,
	"credentials": `coop credentials: show and manage your agent accounts

Usage:
  coop credentials [--json]                   show all accounts
  coop credentials <agent> [--json]           show one agent's accounts
  coop credentials <agent> <account> import   receive an encrypted bundle
  coop credentials <agent> <account> export   make a bundle for a receive code
  coop credentials <agent> <account>          show an account
  coop credentials <agent> <account> default  use it by default
  coop credentials <agent> <account> rm       remove it

USE AN ACCOUNT
  coop claude@work
  coop login claude@work

  The list marks the default account with "default".

Copy or move an account: coop help credentials transfer
Account removal options: coop help credentials rm
Models and failover:     coop help models`,

	"credentials default": `coop credentials <agent> <account> default: choose the default account

Usage: coop credentials <agent> <account> default

  New runs try this account first. Add @account to use only one account.

EXAMPLES
  coop credentials codex work default

Accounts: coop credentials codex`,

	"credentials transfer": `coop credentials <agent> <account> import|export: copy account access offline

  On the destination, start import and leave it open. On the signed-in
  co:op, start export and paste the destination's receive code. Paste the
  encrypted result at the destination. Press Enter on an empty line to finish.

  API keys stay usable on both installations. A subscription moves after you
  confirm MOVE. To recover a missed paste, repeat
  import on the same destination and export to the same receive code.

EXAMPLES
  coop credentials codex build import
  coop credentials codex work export`,

	"credentials rm": `coop credentials <agent> <account> rm: remove a saved account

Usage: coop credentials <agent> <account> rm [--yes]

OPTIONS
  -y, --yes  skip confirmation

  Removes the saved login and its ordinary repository history. Removing the
  default account also deletes the provider's API key lines from agents/env.
  Account-independent editor conversations are kept.
  Choose another default before removing the current default account, unless
  it is the last one.

EXAMPLES
  coop credentials codex old-work rm`,

	"credentials account": `coop credentials <agent> <account>: show an account

Usage: coop credentials <agent> <account>

EXAMPLES
  coop credentials codex personal

Use by default: coop help credentials default
Remove account: coop help credentials rm`,

	"models": `coop models: list models available to each agent

Usage:
  coop models [antigravity|claude|codex|grok] [--refresh] [--json]
  coop models <server> [--json]

LIST MODELS
  coop models                   all agents
  coop models claude            Claude only
  coop models openrouter        every model of a signed-in server
  coop models claude --refresh  refresh Claude models list now
  coop models --json            print the lists and known efforts for scripts

USE A MODEL
  Put :model after the agent name. This works anywhere co:op accepts a target.

  coop claude:opus
  coop loop claude:haiku
  coop fork risky claude:opus --loop

  You can use any model accepted by the agent, even if it is not listed.

SET REASONING EFFORT
  Add /effort after the model, or after the agent to keep its default model.

  coop codex:gpt-6-astra/high
  coop codex/high

  Antigravity, Claude, Codex, and Grok pass the level to their own CLI.

CHOOSE AN ACCOUNT
  Add @account after the model. A --peer target takes no @account: peers use
  the run's accounts.

  coop claude:opus@work
  coop credentials

FULL SYNTAX
  A target is an agent, optionally with a model, effort, fast mode and
  account:

  coop <agent>[:<model>][/<effort>][+fast][@<account>]
  coop codex:gpt-6-astra/high@personal

SET A DEFAULT MODEL
  export COOP_CLAUDE_MODEL=opus

FAILOVER
  Loops and presets can try models in order when one is rate-limited.
  Leave off @account to let co:op also try another signed-in account.
  Add @account when you want to use only that account.

  coop loop claude:opus
  coop loop claude:opus@work

For more details see:
  coop help presets
  coop help loop`,

	"acp": `coop acp: connect your editor to an agent running in a co:op box

Usage:
  coop acp [<target|preset>] [<options>]

EDITOR SETUP
  Set the editor's agent command to coop and its arguments to:

  ["acp"]
  ["acp", "claude"]
  ["acp", "codex:gpt-6-astra/high@personal"]
  ["acp", "frontier"]

  Your editor must support ACP, the Agent Client Protocol.

  Without an agent or preset, co:op starts Claude when it is signed in, and
  otherwise the first signed-in provider in Antigravity, Codex, Grok order,
  using its default account. You can change the provider in the editor's
  Provider menu after connecting.
  With no provider signed in, run coop login <agent>, then reconnect your
  editor.

OPTIONS
` + peerOptionRow + `
` + acpLabelOptionRow + `

` + networkOptionRows + `

SWITCHING AGENTS
  Use the editor's Provider and Account menus to change who runs the session.
  A preset chooses its agents automatically. Select None in Preset to choose
  a provider or account yourself.

  Switching providers carries the conversation into a new agent session.
  Account changes keep the conversation with the same provider.

  With filtered networking, only compatible providers and presets are offered.
  Antigravity, Claude, Codex and Grok support it. Antigravity needs a Google
  sign-in or a Gemini API key, not Vertex AI. Switching never changes this
  session's network rules.

PROJECT BOX
  With filtered networking the editor connects even when this project's box
  cannot start yet. Messages are held, the thread says why, and the session
  moves onto the box once it is ready. co:op rebuilds approved build files
  without asking. New or changed ones need coop build, or /build in the thread,
  which shows where co:op saved them and gives a code that builds exactly
  those files. Unapproved network access needs coop approve, and a broken
  .agent/project.yaml needs fixing. A box that exits as it starts, or does
  not answer within a minute, is tried again after 30 seconds, then after
  twice as long each time, up to 8 minutes. The agent log says why.

TROUBLESHOOTING
  Set COOP_ACP_TRACE=1 in your editor's agent environment to record a trace.
  Trace files are saved as ~/.local/state/coop/acp-trace-<pid>.log and may
  contain your prompts and file contents.

  COOP_ACP_WARM=0 disables background boxes kept ready for provider switching.
  COOP_ACP_CARRY_TOKENS sets the conversation size carried between providers.

  After replacing the co:op binary, send SIGHUP to the specific ACP process
  to reload it. SIGINT and SIGTERM stop it.

For more details see:
  coop help models
  coop help presets
  coop help net`,

	"presets init": `coop presets init: create a preset you can edit

Usage: coop presets init [<name>]

  Creates the frontier template in .agent/presets/.
  The default name is frontier. Existing presets are left unchanged.

  A name uses lowercase letters, digits, '.', '_' and '-', and starts with a
  letter or digit. It cannot be a co:op command or an agent name, because
  coop <name> runs those instead.

EXAMPLES
  coop presets init
  coop presets init review

Learn how presets work: coop help presets`,

	"presets": `coop presets: configure multiple models and providers to work together

Usage:
  coop presets [--json]             list project and global presets
  coop presets <name>               show a preset
  coop presets <name> --export-job  export a global preset for a controller
  coop presets init [<name>]        create a preset (default: frontier)
  coop help <name>                  explain a preset

CREATE A PRESET
  coop presets init
  coop presets init review

RUN A PRESET
  coop frontier                    start the lead agent interactively
  coop loop frontier               work through tasks with this preset
  coop acp frontier                use this preset in your editor
  coop fork risky frontier --loop  work through tasks in a fork

HOW TO DEFINE A PRESET
  A preset is a YAML file that defines:
  - One lead agent.
  - Optional roles for focused work.
  - Optional prompt extensions.

  When you run a preset, co:op starts the lead and tells it which roles are
  available and when to use them. Each role runs with its configured agent,
  model, mode, and prompt. The lead combines their work into the final result.

  Syntax:

    agent:   presets use co:op's standard model, effort, account, and
             failover syntax. For details, see:
               coop help models

    mode:    controls how a role works
               native    runs inside the lead agent's session
               consult   provides read-only advice from another agent
               delegate  edits files for the lead, one at a time, never commits

    when:    tells the lead when to use a role

    prompt:  adds custom instructions to co:op's generated instructions for the
             lead or role

    Every lead in the preset must use a native role's provider. Otherwise
    co:op stops before it starts and shows the role to change.

  Where presets live:
    Project  .agent/presets/<name>/preset.yaml
    Global   ~/.config/coop/presets/<name>/preset.yaml

  A project preset overrides a global preset with the same name.`,

	"tasks": `coop tasks: manage work in .agent/tasks/

Usage: coop tasks [--tasks <path>]... [<command>]

WORK
  ls                         list tasks (also the default)
  add "<title>"              create a task
  claim <id>                 start working on a task
  release <id>               return a task to todo with its handoff notes
  block <id>                 ask for a decision before continuing
  unblock <id> ["<answer>"]  record a decision and return the task to todo
  park <id> ["<reason>"]     set a todo or blocked task aside in the backlog
  done <id>                  move completed work to the archive
  reopen <id> "<feedback>"   return a done task to todo with your feedback
  resume <id>                end a task's wait for a host session
  edit <id>                  set a task's priority and labels

REVIEW
  watch           watch task progress
  decisions [-i]  show questions waiting for your answer
  lint            check task files for missing or inconsistent information

MANAGE
  lease <id>  reserve a task while an agent works outside a loop
  path <id>   print a task's folder path
  queues      print the configured queue paths
  rm <id>     delete a task

TASK STATES
  todo         ready for an agent
  in progress  being worked on
  blocked      waiting for a decision
  done         completed and archived

GET STARTED
  coop tasks add "Fix login retries"
  coop loop claude

  A task folder holds its instructions, progress and decisions.
  Most commands accept a full task ID or a unique part of it.

FOR AI AGENTS
  Create a task with its instructions and checklist:

  coop tasks add "Fix login retries" \
    --context "An expired session retries forever." \
    --acceptance "An expired session returns to sign-in." \
    --approach "Stop retrying after an authentication failure." \
    --subtask "Test an expired session."

  Block a task with a complete decision request:

  coop tasks block choose-storage \
    --question "Where should uploads be stored?" \
    --why "Uploads outgrew one disk, and moving them later means a migration." \
    --option "Local disk: simplest, tied to one machine." \
    --option "Object storage: shared across machines." \
    --recommendation "B. Production runs on more than one machine."

  Get its folder without parsing a listing: coop tasks path <id>
  Before releasing a task, update its state.md with a complete handoff.

PROJECTS
  co:op includes queues listed in .agent/project.yaml.
  Use --tasks <path> to select a queue. Repeat it to include several.
  A queue must be inside the project. Only a fork loop takes one outside it.
  With subprojects, coop tasks add uses the subproject you run it in.
  Elsewhere, choose one with --project <name>.

Command options: coop help tasks <command>`,

	"tasks ls": `coop tasks ls: list tasks and their progress

Usage: coop tasks ls [--tasks <path>]... [<text>] [<options>]

OPTIONS
  --todo            show tasks in Todo, waiting ones too
  --in-progress     show tasks being worked on
  --blocked         show tasks waiting for a decision
  --done            show completed tasks
  --all             show every todo task and the full completed archive
  --label <label>   show tasks with this label
  --project <name>  show root or one subproject, as listed in project.yaml
                    or by its last folder name

  <text> shows tasks whose title or ID contains it, in any letter case.
  Combine state options to show more than one state.
  By default, todo tasks are limited to the next ten to start,
  and completed tasks to the five finished last.
  A label or text filter shows every match.

EXAMPLES
  coop tasks ls --in-progress --blocked
  coop tasks ls login --done
  coop tasks ls --label cli --project web
  coop tasks ls --tasks web/.agent/tasks`,

	"tasks add": `coop tasks add: create a task for you or an agent

Usage: coop tasks add "<title>" [<options>]

OPTIONS
  --project <name>     choose root or a subproject, as listed in project.yaml
                       or by its last folder name; inside a subproject's
                       folder, add uses that subproject
  --tasks <path>       choose one task queue
  --context <text>     explain the problem and why it matters
  --acceptance <text>  describe what must be true when finished
  --approach <text>    describe how to tackle the work
  --subtask <text>     add a checklist item; repeat for more items
  --not-before <time>  keep it from starting before this RFC 3339 time
  --priority <level>   high or low; the loop takes high tasks first
  --label <name>       add a label; repeat for more labels
  --json               print the new task's id, path and state as JSON

  New tasks use the task.md Template in the selected queue's README.md,
  including its checklist. Each subproject uses its own README.md.
  --subtask replaces the <…> step placeholder and keeps the default checklist
  items. Without the text options, co:op creates a template for you to fill in.
  If you use any text option, include --context, --acceptance and --approach.
  Repeat a text option to add another paragraph.

  --not-before writes not_before: <time> in task.md and refuses a time that
  has passed. Until that time the loop and forks skip the task and a claim is
  refused. Edit the line to change it.

  The first task in a new task queue sets the queue up: its README.md, and
  .gitignore lines that keep its task folders out of Git.

EXAMPLES
  coop tasks add "Fix login retries"
  coop tasks add --project web "Fix login retries"
  coop tasks add "Update the parser" --not-before 2026-12-01T14:08:00Z
  coop tasks add "Fix login retries" \
    --context "An expired session retries forever." \
    --acceptance "An expired session returns to sign-in." \
    --approach "Stop retrying after an authentication failure." \
    --subtask "Test an expired session."`,

	"tasks claim": `coop tasks claim: take responsibility for a task

Usage: coop tasks claim <id> [--tasks <path>]... [<options>]

OPTIONS
  --as <label>  name the person or agent working on it
  --pid <n>     bind the claim to an existing process
  --force       take over a person's claim or another live process's

  Moves a todo task to in progress. An agent's claim normally follows its
  process. A claim made at a terminal stays until you release or finish it;
  an agent's claim over it is refused without --force. Taking over a
  process's claim with --force ends its lease, and that process can no
  longer finish, block or release the task.

  A blocked task must return to todo first, through coop tasks unblock, even
  when its decision is answered. Completed tasks stay in the archive. A todo
  task with a not_before time in its task.md is refused until that time.

EXAMPLES
  coop tasks claim login-retries
  coop tasks claim login-retries --as codex --pid 812

Release it: coop tasks release <id>`,

	"tasks release": `coop tasks release: return a task to the queue for another agent

Usage: coop tasks release <id> [--tasks <path>]...

  Before releasing, update state.md with the work completed, checks run and
  anything another agent needs to continue.

  Returns the task to todo and removes your claim. Progress and handoff notes
  are kept. A task being worked on by another process or assigned to a fork
  cannot be released.

EXAMPLES
  coop tasks release login-retries`,

	"tasks lease": `coop tasks lease: reserve a task while work is running

Usage: coop tasks lease <id> [--tasks <path>]... [<options>] [-- <command>...]

OPTIONS
  --as <label>  name the working agent
  --pid <n>     hold the reservation while this process is alive
  --            run a command and release the reservation when it exits

  Claim the task first. Other loops skip it while this reservation is held.
  Without a command, co:op follows your agent's process or the task's claimant.
  With no process to follow, it waits until the task moves or you press Ctrl-C.

EXAMPLES
  coop tasks lease login-retries -- make check
  coop tasks lease login-retries --as codex --pid 812`,

	"tasks block": `coop tasks block: pause a task that needs a decision

Usage: coop tasks block <id> [--tasks <path>]... [<options>]

OPTIONS
  --question <text>        ask the question that needs an answer, on one line
  --why <text>             say what happened and why the task cannot go on
  --option <text>          describe a choice and its tradeoff; repeat for
                           more choices, lettered A, B, C in that order
  --recommendation <text>  start with the letter of the choice you
                           recommend, then explain why: "B. <why>"

  Without these options, creates decision.md for you to fill in.
  If you use any of them, include a question, why, at least one option, and a
  recommendation. Existing answers and decision notes are never overwritten.
  Write each option without a letter. A recommendation that starts with no
  option's letter is refused, and the task stays where it is.
  The text cannot hold a Markdown heading line or an HTML comment marker.
  On a blocked task, the question is added to the open ones in decision.md,
  and the task returns to todo only once each has an answer. When every
  question already has an answer, the new one replaces them and log.md keeps
  them.

FOR AI AGENTS
  coop tasks block choose-storage \
    --question "Where should uploads be stored?" \
    --why "Uploads outgrew one disk, and moving them later means a migration." \
    --option "Local disk: simplest, tied to one machine." \
    --option "Object storage: shared across machines." \
    --recommendation "B. Production runs on more than one machine."

ANSWER A QUESTION
  coop tasks unblock choose-storage "Use object storage."`,

	"tasks unblock": `coop tasks unblock: record a decision and return a task to todo

Usage: coop tasks unblock <id> ["<answer>"] [--tasks <path>]... [<options>]

OPTIONS
  --question <n>       answer question n of decision.md, counting from 1
  --if-question=<key>  answer only if question_key from status still matches

  Provide your answer here, or fill in Resolution in decision.md first.
  With no answer, it records the answers decision.md holds as yours and
  prints each one, also for a task already back in todo or in progress
  whose answers were typed into the file.
  An answer goes to the first open question unless --question names one.
  While a question is open, an answer another question already holds needs
  --question, since it may be a retry or the answer to the open question.
  The task returns to todo once every question in decision.md has an answer.
  co:op keeps the decision with the task so the next agent can continue.
  Without --tasks, it also looks in the queues your forks work from.
  In a fork's own checkout, it answers the task in the fork's project.
  On a fork's task in progress, it accepts the commit at the fork's HEAD as
  the task's work: only at a terminal, with the fork stopped, and only when
  that commit is the task's one commit and nothing else reopened the task.

EXAMPLES
  coop tasks unblock login-retries "Return to sign-in after the first failure."
  coop tasks unblock choose-storage --question 2 "Keep uploads for 30 days."

Questions waiting for you: coop tasks decisions -i`,

	"tasks park": `coop tasks park: set a todo or blocked task aside in the backlog

Usage: coop tasks park <id> ["<reason>"] [--tasks <path>]...

  Moves the task to the backlog with its folder and log, so no loop or agent
  takes it or returns it to todo. Your reason is saved in the task's log.
  A blocked task's decision is left unanswered and moves with it, so it
  stays open. Release a task in progress before you park it.
  coop backlog promote returns it to the queue, blocked while its decision is
  open.

EXAMPLES
  coop tasks park login-retries "After the release."
  coop tasks park choose-storage "Not this quarter."

Questions waiting for you: coop tasks decisions -i`,

	"tasks done": `coop tasks done: move completed work to the archive

Usage: coop tasks done <id> [--tasks <path>]... [<options>]

OPTIONS
  --force      close it despite an unfinished checklist, or with several
               commits carrying its Coop-Task trailer while a review waits on it
  --from-fork  complete a fork's task whose commit is already on this branch

  Finish the checks and commit the task's work first.
  The task must have at least one checklist item, with every item checked.
  Its state.md must not keep the template's <…> text in Done so far or Traps.
  Leave required checks open if they failed, could not run, or have not run.
  A blocked task waits until a person answers its decision.
  co:op moves the task to done and removes its temporary files.
  The task's instructions, progress and saved evidence stay in the archive.

  A task nobody ever wrote closes as it stands, and its log says so. That is
  a task where every checklist item is still the template's <…> text, state.md
  is missing or still holds the template's text, and no commit carries its
  Coop-Task trailer. A box's task tools and the loop still refuse it.

  Follow-up commits may carry the task's trailer too. co:op closes it and
  lists them in its log, unless a loop is running in the checkout or a final
  review waits on the task itself. A final review that waits on an earlier
  task does not hold the close back. co:op prints that task, and its review
  can still reopen it. A task reopened before such commits still closes when
  every commit carrying the other task's trailer came after the reopen. If
  one came earlier, done says to block the reopened task and unblock it first.

  --force is for a person at a terminal who has checked the work. co:op leaves
  the checklist as it is and notes what was open in the task's log.
  It also closes a task with several commits carrying its trailer while a
  final review waits on it, for example when the commits are already
  published. The log lists them, and a later review cannot reopen the task.
  The close still waits for a running loop to end.
  Agents never use it.

  A fork's task completes when you merge the fork. If you brought the commit
  with its Coop-Task trailer to this branch yourself, --from-fork completes
  the task, notes that in its log and keeps the stopped fork. A later merge
  skips that commit if you brought it over unchanged. It also needs a person
  at a terminal.

EXAMPLES
  coop tasks done login-retries`,

	"tasks reopen": `coop tasks reopen: return a done task to todo with your feedback

Usage: coop tasks reopen <id> "<feedback>" [--tasks <path>]... [--json]

OPTIONS
  --json  print the reopened task as JSON

  co:op adds your feedback to task.md as the next round, quoted, with one
  new checklist item for it. The next worker reads it before anything else.
  The task returns to todo, for whichever loop or agent takes it next.

  When one commit on this branch carries the task's Coop-Task trailer, the
  task keeps it. Its fix is one more commit without the trailer, or none when
  the feedback asks only for a check or an answer. The final review checks
  both commits.

  When two commits carry the trailer, as after a follow-up commit outside a
  loop, the task keeps that pair: the newer commit must be built on the older
  one and change files. The fix follows the same rules, and the final review
  checks all three.

  A blocked task takes your answer instead: coop tasks unblock.
  co:op refuses while a loop's final review is running, and for a task with
  more than two commits carrying its trailer, or two it cannot keep.
  While another co:op process is landing or checking commits in this
  checkout, the reopen waits up to 20 seconds for it, then changes nothing.

EXAMPLES
  coop tasks reopen login-retries "Stop retrying after a 401."
  coop tasks reopen login-retries "$(cat review.md)" --json

EXIT STATUS
  0  the task is back in todo
  1  co:op refused it, or could not read the queue or move the task
  2  invalid arguments, or the ID matches no task or several
  3  the task has commits a loop cannot finish it again on
  4  another co:op process kept the checkout busy; nothing was changed`,

	"tasks resume": `coop tasks resume: end a task's wait for a host session

Usage: coop tasks resume <id> [--tasks <path>]... [--json]

OPTIONS
  --json  print the task's ID and each task.md co:op changed as JSON

  An agent in a box sets needs_host in a task's task.md when its next step
  needs access only the host has. The loop and forks skip the task until
  the line is gone.

  Run this after the host step is done. co:op removes the needs_host line and
  prints the path of each task.md it changed. No other line changes, and the
  task stays in todo or in progress.

  A task a fork holds has two task.md files: the project's, and the copy the
  fork's agent reads. co:op removes the line from both.

  co:op refuses, and changes nothing, while a box works on the task, while a
  running agent session other than yours holds its claim, and for a task
  with no needs_host line.

EXAMPLES
  coop tasks resume describe-the-build
  coop tasks resume describe-the-build --json`,

	"tasks edit": `coop tasks edit: set a task's priority, place in the queue, labels and wait

Usage: coop tasks edit <id> [--tasks <path>]... [<options>]

OPTIONS
  --priority <level>  high, normal or low; normal removes the priority line
  --before <id>       move a todo task just before another todo task
  --after <id>        move a todo task just after another todo task
  --label <name>      add a label; repeat for more labels
  --no-label <name>   remove a label; repeat for more labels
  --waits-on <id>     make a todo task wait until another task is done
  --no-waits-on       remove a todo or blocked task's wait; a blocked task
                      stays blocked
  --json              print the task's id, path, state, priority, labels,
                      rank and wait as JSON

  Edit rewrites the priority, rank, labels, waits_on and updated lines of
  task.md and keeps the rest of the file. It also edits an idea in the
  backlog. A completed task cannot be edited. A label uses letters, digits,
  and - _ . / only.

  --before and --after work in one queue. The task takes the other task's
  priority, and each todo task of that priority gets a rank line, so the
  loop takes them in the new order. A task with no rank comes after the
  ranked ones. --priority clears a task's rank.

  --waits-on names a task in any queue of the project. The loop and forks
  skip the task until the other one is done. Edit refuses a wait on the
  task itself, on a done task, or on a task that waits for this one in turn.
  log.md records who set or removed the wait.

EXAMPLES
  coop tasks edit login-retries --priority high
  coop tasks edit login-retries --before cache-warmup
  coop tasks edit login-retries --label ui --no-label backend
  coop tasks edit login-retries --waits-on cache-warmup`,

	"tasks path": `coop tasks path: print a task's folder path

Usage: coop tasks path <id> [--tasks <path>]...

EXAMPLES
  coop tasks path login-retries`,

	"tasks queues": `coop tasks queues: print task queue paths

Usage: coop tasks queues [--held | --waiting] [--tasks <path>]...

  Prints one absolute path per line. By default, includes the project's queues.

OPTIONS
  --held     print in-progress tasks a fork, a loop or another agent holds
  --waiting  print todo tasks that cannot start yet: they wait for another
             task to finish, or for their not_before time

EXAMPLES
  coop tasks queues
  coop tasks queues --held
  coop tasks queues --waiting`,

	"tasks decisions": `coop tasks decisions: show questions waiting for your answer

Usage: coop tasks decisions [--tasks <path>]... [-i]

OPTIONS
  -i, --interactive  read and answer each question interactively

  A task that asks several questions lists each open one with its number.
  Forks ready to merge follow the questions, with the commands that review
  and merge them. With -i, :r reviews a fork and :m merges it.

EXAMPLES
  coop tasks decisions
  coop tasks decisions -i
  coop tasks unblock login-retries "Return to sign-in after the first failure."`,

	"tasks lint": `coop tasks lint: check task files for missing or inconsistent information

Usage: coop tasks lint [--tasks <path>]...

  Checks the task folders, frontmatter, required sections, decisions and waits.
  It also lists tasks that still hold the template's <…> text. The loop still
  works such a task: its agent fills the text in first. A finished task is
  listed when its state.md keeps template text.
  Returns a nonzero exit status when it finds a problem.

EXAMPLES
  coop tasks lint`,

	"tasks rm": `coop tasks rm: permanently delete task folders

Usage: coop tasks rm <id> [--tasks <path>]... [--yes]
       coop tasks rm --all-done [--tasks <path>]... [--yes]

OPTIONS
  --all-done   delete every completed task in the selected queues
  -y, --yes    skip confirmation

  Deletes task instructions, progress and saved evidence. Git commits remain.
  To archive finished work, use coop tasks done instead.

EXAMPLES
  coop tasks rm abandoned-task
  coop tasks rm --all-done`,

	"tasks watch": `coop tasks watch: watch task progress

Usage: coop tasks watch [--tasks <path>]... [--json]

OPTIONS
  --json  print one snapshot for scripts

  Problems that need attention show too.
  The live view closes when the queue is done and its activity has stopped.
  Press Ctrl-C to leave the view. In a pipe, co:op prints one static snapshot.

EXAMPLES
  coop tasks watch
  coop tasks watch --tasks web/.agent/tasks`,

	"backlog": `coop backlog: save ideas that need more planning

Usage: coop backlog [--tasks <path>]... [<command>]

COMMANDS
  ls             list ideas (also the default)
  add "<title>"  save an idea
  promote <id>   move an idea to the task queue
  rm <id>        delete an idea

  Backlog items live in .agent/tasks/xx_backlog/.
  The loop and agents skip them until you promote them.
  Put work that is ready to start directly in coop tasks.

EXAMPLES
  coop backlog add "Redesign account permissions"
  coop backlog promote account-permissions

Command options: coop help backlog <command>`,

	"backlog ls": `coop backlog ls: list saved ideas

Usage: coop backlog ls [--tasks <path>]... [<text>] [<options>]

OPTIONS
  --project <name>  show root or one subproject, as listed in project.yaml
                    or by its last folder name

  <text> shows ideas whose title or ID contains it, in any letter case.
  By default, includes every configured project queue.
  Repeat --tasks to select several queues.

EXAMPLES
  coop backlog ls permissions
  coop backlog ls --project web
  coop backlog ls --tasks web/.agent/tasks`,

	"backlog add": `coop backlog add: save an idea for later

Usage: coop backlog add "<title>" [<options>]

OPTIONS
  --tasks <path>       choose one task queue
  --context <text>     explain the problem and why it matters
  --acceptance <text>  describe the intended result
  --approach <text>    describe a possible approach
  --subtask <text>     add a checklist item; repeat for more items
  --priority <level>   high or low
  --label <name>       add a label; repeat for more labels
  --json               print the new idea's id, path and state as JSON

  Without the text options, co:op creates a template for you to fill in.
  If you use any text option, include --context, --acceptance and --approach.
  Repeat a text option to add another paragraph.

EXAMPLES
  coop backlog add "Redesign account permissions"
  coop backlog add "Redesign account permissions" --tasks web/.agent/tasks

Ready to start: coop backlog promote <id>`,

	"backlog promote": `coop backlog promote: move an idea to the task queue

Usage: coop backlog promote <id> [--tasks <path>]...

  Fill in its problem, completion criteria and approach before promoting it.
  The task becomes todo, where an agent or loop can pick it up.
  A parked task with an open decision comes back blocked, with its question.

EXAMPLES
  coop backlog promote account-permissions`,

	"backlog rm": `coop backlog rm: permanently delete a saved idea

Usage: coop backlog rm <id> [<options>]

OPTIONS
  --tasks <path>           choose a task queue (repeat for more)
  --if-unchanged <sha256>  delete only if task.md matches this digest
                           requires the full ID and one --tasks path
  -y, --yes                skip confirmation

  Deletes the idea's folder, including its notes and saved files.

EXAMPLES
  coop backlog rm account-permissions`,

	"fork acp": `coop fork <name> acp: use an existing fork from an ACP editor

Usage: coop fork <name> acp [<target>] [<options>]

OPTIONS
` + peerOptionRow + `
` + acpLabelOptionRow + `
` + networkOptionRows + `

  Without a target, co:op starts the target the fork was made with or last
  switched to. Choose another model or effort in your editor. A fork made
  from a preset runs that preset, with its roles and fallback models.

  Open the parent project in your editor. co:op maps it to the fork. The fork,
  provider and account stay fixed, or the preset does.

EXAMPLES
  coop fork myfork acp
  coop fork myfork acp claude:opus

Create the fork first: coop fork myfork claude
Editor setup:          coop help acp`,

	"fork ls": `coop fork ls: show forks and their progress

Usage: coop fork ls [--json]

OPTIONS
  --json  print workspace details for scripts

  Shows each fork's agent, activity, tasks, changes and reported cost.
  Isolated forks are marked. A summary line counts the forks and names
  the ones that failed, conflict with your branch or are ready to merge.

EXAMPLES
  coop fork ls`,

	"fork review": `coop fork review: inspect a fork before merging

Usage: coop fork review <name> [<options>]

OPTIONS
  --stat            show a change summary instead of the full diff
  --tool            open the diff with your global Git diff tool
  --open            open the fork in your editor
  --gate            test a temporary copy rebased onto your current branch
  --json            print the review as JSON with the diff unless you use --stat
  --blob <full-id>  write one reviewed file version to stdout (up to 16 MiB)

  Shows commits, the agent's task notes and changes that need your attention.
  Counts and diffs include committed changes only. Uncommitted fork work gets
  a warning. Open the fork, commit intended files, then review again.
  --gate leaves the fork and your working tree unchanged, and reports each
  check named in gate: on its own line. It cannot be used with --open. With
  --json, each check's output goes into the JSON and to stderr as it is
  printed. --json cannot be used with --tool or --open.

  co:op reviews an isolated fork's saved private commits even when your main
  checkout has uncommitted changes. --open and COOP_REVIEW_CMD use a private
  copy of the committed files, separate from the agent's workspace.
  Edits to the copy are never merged. co:op prints the copy's folders. Delete
  them when you finish.

EXAMPLES
  coop fork review myfork
  coop fork review myfork --stat --gate
  coop fork review myfork --json --gate

Merge after review: coop fork merge myfork`,

	"fork rework": `coop fork rework: send your feedback to a fork's agent and start it

Usage: coop fork rework <name> "<feedback>" [--task <id>]... [--json]

OPTIONS
  --task <id>  the fork's task that takes the feedback; repeat for more
  --json       print the fork, its tasks and the start command as JSON

  A fork ready to merge reopens its newest task with your feedback, or the
  tasks --task names. Its reviewed version stays in history and cannot be
  merged until the loop fixes the task and a final review passes again. The
  task keeps its commit; the fix is one more commit without the trailer.

  A stopped fork's task in progress takes the feedback as it is. A fork
  working on no task gets a new project task made from the feedback, already
  assigned to it.

  co:op adds your feedback to the task's task.md as the next round, quoted,
  with one new checklist item, then starts the fork's loop in the background
  with its saved agent and options, limited to that task. co:op refuses while
  the fork runs, after its branch changed since its review, and for a blocked
  task: coop tasks unblock takes your answer.

EXAMPLES
  coop fork rework api "Verify the Stripe signature before parsing."
  coop fork rework api "$(cat review.md)" --task stripe-signatures`,

	"fork merge": `coop fork merge: bring a fork's commits into your current branch

Usage: coop fork merge <name> [<options>]
       coop fork merge --all [<options>]

OPTIONS
  --all                       merge eligible forks one at a time
  -f, --force                 allow changes otherwise blocked by the merge
                              policy
  --sparse-checkout <digest>  accept the project's sparse checkout that coop
                              fork review --json showed, and no other
  -y, --yes                   confirm merging and removal without prompting

  Review first: coop fork review <name>. Your checkout must have no
  uncommitted changes to tracked files, and the fork must be stopped.
  co:op rebases the commits, runs configured project checks and merges the
  result. --force does not bypass those checks.

  For isolated forks, --force cannot bypass risky-file or nested-Git policy.
  co:op saves the exact changes to merge before updating your checkout. If the
  merge is interrupted, keep its journal and saved private files, then rerun
  merge. If the checkout is only partly updated or changed by another process,
  co:op stops for recovery. Do not reset, stash, delete an index.lock you
  cannot identify, or recreate or remove the fork.

  After merging, co:op asks before deleting a clean fork. With --all, one prompt
  confirms every merge and deletion. Forks with uncommitted work are kept.
  Removing a fork also removes its service containers and Docker volumes.

EXAMPLES
  coop fork review myfork
  coop fork merge myfork
  coop fork merge --all`,

	"fork rm": `coop fork rm: delete a fork and its local work

Usage: coop fork rm <name> [<options>]
       coop fork rm --gone [--yes]

OPTIONS
  -f, --force  stop active work and discard uncommitted or unmerged changes
  --gone       remove the fork records of repositories that no longer exist
  -y, --yes    skip confirmation

  Deleting a fork removes its files and local session data, plus its service
  containers and Docker volumes.
  A fork that holds assigned tasks, reviewed changes or proposed tasks is
  deleted only with --force. Its assigned tasks then return to the project
  queue, and proposed tasks not yet imported are discarded. Tasks already
  imported into the project are kept.

  While a box of the fork other than its background loop is open or waits
  for cleanup, rm deletes nothing, even with --force, and names the coop stop
  command for each box. A fork folder that holds only empty folders counts as
  deleted, and rm removes it with the fork's records.

  co:op keeps each project's fork records until you delete its forks. With
  --gone, run from anywhere at a terminal (--yes does not replace a person), it
  lists the repositories that no longer exist and asks before removing their
  records and any empty record folders. A repository counts as gone only when
  it and its forks folder are missing but the folder that held it still holds
  other files and is on the same disk as the folder above it. Any other
  repository keeps its records. A repository you moved loses them. Records
  with no repository in them, such as those of a fork that never took a task,
  stay too: co:op cannot tell whose they are.

EXAMPLES
  coop fork rm myfork
  coop fork rm myfork --force
  coop fork rm --gone`,

	"fork stop": `coop fork stop: stop a fork's background loop

Usage: coop fork stop <name>

  Stops the worker and its running boxes. The fork's work and assigned task stay
  available so you can continue it later.

EXAMPLES
  coop fork stop myfork
  coop fork myfork claude --loop`,

	"fork logs": `coop fork logs: show a fork's loop output

Usage: coop fork logs [<name>] [--follow] [--all]
       coop fork logs <name> --task <id> [--follow]

OPTIONS
  -f, --follow  keep showing new output, starting at the latest run
  --all         with --follow, start at the first run
  --task <id>   show only the attempts of this task

  Without --follow, shows every run. Without a name, includes all forks and
  labels each line with its fork name.
  --task takes a whole task ID and skips other tasks' attempts and the
  reviews. With --follow, it shows each new attempt of that task.
  Press Ctrl-C to leave the log view. The loop keeps running.

EXAMPLES
  coop fork logs myfork
  coop fork logs myfork --follow
  coop fork logs myfork --task my-task --follow
  coop fork logs --follow`,

	"fork path": `coop fork path: print a fork's folder path

Usage: coop fork path <name>

EXAMPLES
  coop fork path myfork`,

	"fork open": `coop fork open: open a fork in your editor

Usage: coop fork open <name>

  Uses COOP_EDITOR, your global Git editor or an available editor.

EXAMPLES
  coop fork open myfork`,

	"context": `coop context: show the instructions relevant to your work

Usage: coop context [<path>...] [<options>]

OPTIONS
  --changed       use files changed in Git
  --task <id>     use paths listed in a task's frontmatter
  --tasks <path>  choose a queue for --task; repeat for more queues
  --rendered      print the selected files' contents
  --json          print the selection for scripts

  co:op includes shared agent instructions and any matching context routes.
  Use paths relative to the repository root, even inside a subproject.
  Inside a subproject, its path and its own AGENTS.md are included.
  You can combine explicit paths, --changed and --task.
  Choose either --rendered or --json for the output format.

EXAMPLES
  coop context web/src/app.ts
  coop context --changed
  coop context --task login-retries --rendered

CONFIGURE ROUTES: .agent/project.yaml
  context:
    routes:
      - paths: ["web/**"]
        include: [.agent/kb/web.md]

  This includes .agent/kb/web.md when the selected work is under web/.`,

	"secrets": `coop secrets: keep API secrets out of boxes and find exposed ones

Usage: coop secrets [<command>]

COMMANDS
  find                   check project files for exposed secrets
  ls                     list saved secrets (also the default)
  add <NAME> <host>...   save this project's value of a secret
  use <NAME> [<folder>]  use a value another project already has
  rm <NAME>              stop using a secret here, or delete it

  In the box, a saved secret's environment variable holds a fake value. co:op
  replaces it with the real value only on requests that box.secrets lists in
  .agent/project.yaml and that you approved with coop approve.

  A name can have several values. Each value belongs to the projects you gave
  it to, and a project has one value of a name at most.

EXAMPLES
  coop secrets find
  coop secrets add GH_TOKEN api.github.com github.com
  coop secrets rm GH_TOKEN

Command options: coop help secrets <command>`,

	"mcp": `coop mcp: choose which projects get your MCP servers

Usage: coop mcp [<command>]

COMMANDS
  ls                          list your servers and who gets them (also the
                              default)
  projects <server> <folder>...
                              give a server only to these projects

  The servers are the ones in your shared MCP file. A server goes to every
  project until you choose its projects here. A project that does not get a
  server does not get its token either.

EXAMPLES
  coop mcp
  coop mcp projects sentry ~/src/web ~/src/api

Command options: coop help mcp <command>`,

	"mcp ls": `coop mcp ls: list your MCP servers and the projects that get them

Usage: coop mcp ls [--json]

OPTIONS
  --json  print every server with all of its projects for scripts

  Lists the servers of your shared MCP file. A project's own servers, in mcp:
  of .agent/project.yaml, are not in this list.

EXAMPLES
  coop mcp ls
  coop mcp ls --json`,

	"mcp projects": `coop mcp projects: give an MCP server to chosen projects

Usage: coop mcp projects <server> (--all | --none | <folder>...)

OPTIONS
  --all   give the server to every project, also future ones
  --none  give the server to no project

  The folders replace the server's list of projects. Forks get the servers of
  the project they were made from. The boxes of other projects do not get the
  server or the token variables that only it reads.

  Running boxes keep their servers until they restart.

EXAMPLES
  coop mcp projects sentry .
  coop mcp projects sentry ~/src/web ~/src/api
  coop mcp projects sentry --all`,

	"secrets ls": `coop secrets ls: list saved secrets

Usage: coop secrets ls [--json]

OPTIONS
  --json  print every value with all of its hosts and projects for scripts

  One row per saved value: the secret's name, the hosts it may be sent to,
  the projects that use it and how runs on this machine used the name: how
  many requests carried it, when the last one did, and any request co:op
  refused. Never the value. A row with more than two hosts or projects shows
  the first two and how many more.

EXAMPLES
  coop secrets ls
  coop secrets ls --json`,

	"secrets add": `coop secrets add: save this project's value of a secret

Usage: coop secrets add <NAME> <host>... [--own]

OPTIONS
  --own  give this project a value of its own and leave the value it shared

  Asks for the value without showing what you type. It never comes from a
  pipe or an argument, so it stays out of shell history.

  The value is saved for the project you run the command in. Other projects
  cannot use it until you run coop secrets use there. Saving again replaces
  the value and hosts for every project that shares it; --own replaces them
  for this project only.

  The hosts are a limit the project cannot widen: box.secrets can use the
  secret only on requests to them. *.example.com matches one label under
  example.com. Secrets are kept in co:op's config folder, which no box reads.

  To use it, list its requests under box.secrets in .agent/project.yaml,
  then run coop approve.

EXAMPLES
  coop secrets add GH_TOKEN api.github.com github.com
  coop secrets add GH_TOKEN api.github.com --own`,

	"secrets use": `coop secrets use: use a value another project already has

Usage: coop secrets use <NAME> [<project folder>]

  Gives this project a saved value of the secret, with no value typed. With
  one saved value of the name, that one. With several, name the folder of a
  project that uses the one you want. The project leaves the value it used
  before.

EXAMPLES
  coop secrets use GH_TOKEN
  coop secrets use GH_TOKEN ~/src/other-project`,

	"secrets rm": `coop secrets rm: stop using a secret here, or delete it

Usage: coop secrets rm <NAME> [--all] [--yes]

OPTIONS
  --all      delete every saved value of the name, for every project
  -y, --yes  skip confirmation

  Without --all, this project stops using its value. The value is deleted
  when no other project uses it; co:op asks first, because it cannot show or
  restore a value. Running boxes keep the value until they stop. A project
  that still lists the secret under box.secrets as required cannot start
  until it has a value again, or you remove the entry and run coop approve.
  A box starts without an optional one.

EXAMPLES
  coop secrets rm GH_TOKEN
  coop secrets rm GH_TOKEN --all`,

	"secrets find": `coop secrets find: check project files for exposed secrets

Usage: coop secrets find [--include-ignored]

  Checks tracked and untracked files, plus co:op's task files and notes.
  Possible secrets are reported by file and line. Their values stay hidden.
  Returns a nonzero status if possible secrets remain or the scan cannot finish.

OPTIONS
  --include-ignored  also check other Git-ignored files the box can read

FALSE POSITIVES
  Add the entries printed by a scan to .coopsecretsignore in your project root.
  Each entry needs a reason. You can edit many entries together in that file.

  IDs stay the same when line numbers change. A changed value or file path,
  or a removed entry, is checked again.

  .coopsecretsignore skips exact findings in this check.
  .coopignore hides files from the box.`,

	"loop": `coop loop: let agents work through your task queue

Usage: coop loop [<target|preset>] [<options>]
       coop loop logs [--follow] [--all] [--task <id>]
       coop loop stop

HOW IT WORKS
  A fresh agent works on each task, then a final review checks the work and
  can reopen tasks. co:op continues until it passes or needs your decision.
  Tasks run in folder order. Setting priority: high or priority: low in a
  task.md's frontmatter moves the task ahead or back.

OPTIONS
  --tasks <path>         choose a task queue; repeat for more queues
` + peerOptionRow + `
  --review-task <id>     add a completed task with a valid completion record
                         to the final review; repeat to add more
  --review-only          finish the final review an earlier run left pending,
                         then stop without starting other tasks
  --reread-prompts       use .agent/loop.yaml's review prompts for a pending
                         final review whose stored ones are too long for a
                         box; needs a terminal
  --max-tasks <n>        pause after N tasks finish or become blocked
  --task <id>            work only this task, then pause; repeat for more
  --preflight            before starting, resolve answered decisions and
                         release stale claims
  --no-preflight         skip that check
  --no-mcp               run without configured MCP servers
  --debug-on-fail        open a box shell after a failure; retry when you exit
  -d, --detach           run the loop in the background
` + networkOptionRows + `

  --max-tasks pauses before the final review. The limit must be positive.
  --task takes a whole task ID in Todo or In progress. The tasks run in the
  order given, and the run pauses before the final review.
  --review-only still works the tasks that review reopens. Its exit status
  reports that review alone, not the tasks left in the queue.
  --debug-on-fail opens a shell only when running in a terminal.

EXAMPLES
  coop loop claude
  coop loop frontier
  coop loop codex --max-tasks 1
  coop loop claude --review-only

STOP AND CONTINUE
  Press Ctrl-C to finish the current attempt and its required review, then stop.
  Press it again to stop immediately. Run the same command to continue.
  Without a terminal, SIGINT does the same. SIGTERM and SIGHUP stop immediately.
  For a background fork loop: coop fork stop <name>

RUN IN THE BACKGROUND
  coop loop claude -d                  start the loop and return at once
  coop loop logs --follow              follow its output from the latest run
  coop loop logs --follow --all        follow it from the first run
  coop loop logs --task <id> --follow  follow only the attempts of one task
  coop loop stop                       stop it immediately

  A background loop never asks for input. Anything that needs you, such as
  network access to approve, stops it. coop status --json shows it running,
  or its exit status and error once it ends. One loop runs per checkout,
  in the background or not.

CONFIGURE STEPS: .agent/loop.yaml
  preflight  optional queue check before starting
  work       the agent that works on each task
  between    optional review after each task
  signoff    final review of completed work
  verify     optional checks after the final review

  Set work.agent to choose the default when no target or preset is given.
  Review steps can each use their own agent and prompt. Signoff prompts add to
  co:op's built-in review. Between and verify prompts define those checks and
  are required when enabled.
  Changes to this file apply when you restart the loop.

  Step options:
    preflight  enabled, prompt
    work       agent, command
    between    enabled, agent, prompt, writes
    signoff    agent, prompt, rounds, writes
    verify     enabled, agent, prompt, writes

  agent: accepts a list of targets or presets. See coop help models.
  writes: tasks keeps reviews read-only, and repo lets reviewers edit source.
  mcp: false disables MCP servers for every step.

NETWORK ACCESS
  The run's approved access applies to its work and review agents for the
  whole loop. See coop help net for rules and approvals.

EXIT STATUS
  0    review and enabled final checks passed, or the task limit was reached.
       Also when this run's review passed and other agents hold the rest
  1    the run failed or could not start, final checks failed, or work
       remains. Also when other agents hold every task and this run completed
       none. A preset or .agent/loop.yaml that does not load is a run that
       could not start
  2    rejected input, such as an unknown option or target, or a preset name
       nothing defines
  3    stopped for a decision
  130  interrupted before the final verdict`,

	"up": `coop up: start this project's services and dev server

Usage:
  coop up [--serve [--watch]]
      [--json | --digest <digest> --yes [--allow-secret-files] [--restart-uses]]

  Starts the services in .agent/compose.yml, or the file set as box.compose in
  .agent/project.yaml, and waits until they are ready. Agents reach each
  service by its Compose name. Running it again is safe.
  Requires Apple Container or Docker with Compose support.

  First, for each uses: entry with start: auto whose dev server is not
  running, it runs coop up --serve in that project's checkout and waits for
  its ports: 2 minutes, or its ready_timeout, from when that dev server
  starts, and longer while it keeps writing output. That dev server keeps
  running after this one stops. When coop approve changed the ports used
  from a dev server coop up started, it offers to restart it. A start with
  --digest restarts it only with --restart-uses. See coop help uses.

OPTIONS
  --serve               then run serve.command in a box, as
                        coop run -- <command> does, and print its output.
                        Ctrl-C stops the box; the services keep running. The
                        exit status is the command's. In a filtered project the
                        box starts the services its approved rules name
                        instead; in an offline project, none.
  --watch               with --serve, run the command again when the box's build
                        files, the Compose file or a file serve.watch matches
                        changes, and after it crashes: 1 second later, then
                        twice as long each time, up to 30 seconds. In an open
                        project co:op first rebuilds the box or starts the
                        services again. The command reads no terminal input.
                        Ctrl-C stops it, with exit status 130.
  --json                print the approvals a start would ask about as JSON,
                        with a digest of everything a yes saves, and start
                        nothing. With --serve, the review also covers the
                        dev server, and only a --serve start takes its digest.
                        start_uses lists the uses: dev servers the start
                        starts first. A service that reads secret files or
                        outside volumes gets its image downloaded when it is
                        not on this computer, to pin its ID; a line on stderr
                        names the image while it downloads
  --digest <digest>     with --yes, start with the review --json printed, only
                        while it still has that digest
  --yes                 with --digest, approve the review's Docker volumes
  --allow-secret-files  with --digest, let the services read the review's secret
                        files; without it they stay hidden
  --restart-uses        with --digest, restart the uses: dependencies the review
                        lists in restart_uses; without it they keep running

DEV SERVER: .agent/project.yaml
  serve:
    ports: [5173]                           # published at stable host ports
    command: npm run dev -- --host 0.0.0.0  # run in a box
    watch: [config/*.json]                  # restart on these with --watch

  The command is split into words like gate:, never run by a shell; for
  shell syntax, use bash -c '...'. The box gets each port's host URL in
  COOP_SERVE_URL_<port> and prints the URLs as it starts. A program on this
  computer reads them from coop status --json: serve_ports lists each box
  port with its host port, and published is true while a box publishes it.
  A coop run with the same command uses the dev server's host ports.
  Other terminal boxes print ports of their own. serve.watch globs are
  relative to the repository: * matches within a folder, ** across
  folders. A port can carry a name for projects that use this one, as
  {port: 5173, name: api, ready: /health, scheme: http}.

APPROVALS
  co:op asks at a terminal before a service may read a hidden secret file
  through a read-only bind, or use an external or custom-named Docker volume.
  Declining a volume or a changed image stops startup. Declining a first
  secret-file approval starts the services with the file hidden.
  Automatic and filtered starts, and a start with neither a terminal nor
  --digest, refuse such volumes even after approval. A program shows the
  review from --json and answers it with --digest, for coop up and
  coop up --serve alike. An approval applies to this checkout's exact
  Compose file and the service's local image, so any change asks again.

Add services:  coop init --services
Stop services: coop down
Guide:         https://coop.dryga.com/box.html#project-services`,

	"stop": `coop stop: stop one running box of this project

Usage: coop stop <id> [--kill] [--json]

  <id> is a box's id in coop status --json, under runs. A prefix of four
  characters or more is accepted when only one box has it. Without <id>,
  the running boxes are listed with their kind, role, age, fork and task.

  The co:op process that runs the box gets SIGTERM and removes the box and
  what it started. A process still running after 15 seconds gets SIGKILL.
  co:op then removes the containers and the record a killed process left.
  A box whose process had already ended is cleaned the same way.

  In an editor session each box has its own process, so stopping one box
  keeps the session.

OPTIONS
  --kill  send SIGKILL at once, without waiting
  --json  print the result: id, kind, role, pid, result (stopped, killed or
          already_gone) and containers_removed

  A box started on another operating system, or a process co:op cannot
  identify, is refused and gets no signal.

Background loop: coop loop stop
Fork loop:       coop fork stop <name>`,

	"uses": `coop uses: list the other projects' dev servers this project uses

Usage:
  coop uses
  coop uses set <name> <folder|URL>
  coop uses set <name>.<key> <value>
  coop uses unset <name>

  Lists each uses: entry in .agent/project.yaml: the checkout or URL it
  resolved to, whether its ports answer, and the value of each variable.
  In a project with serve.ports, also lists the projects approved on this
  computer that use it, with the URLs in COOP_CONSUMER_URLS.

  co:op looks for a dependency in the folder its path: names, when that
  checkout has a remote that matches repo:, then among the projects co:op
  has run in on this computer.

COMMANDS
  set <name> <folder|URL>    use this checkout, or a dev server at this URL,
                             on this computer
  set <name>.<key> <value>   set a value a URL can't give, such as
                             server.mqtt_path /mqtt
  unset <name>               remove what set recorded for the dependency

DEPENDENCIES: .agent/project.yaml
  uses:                          # other projects' dev servers
    api:                         # the name coop uses shows
      repo: github.com/acme/api  # matched against the checkout's remotes
      path: ../api               # where to look first
      env: {API_URL: api}        # API_URL is the URL of the port api

  A value is a port name, a provides: name, or text with names in braces,
  such as "{api.url}/v2". A port offers {api.url}, {api.host}, {api.port}
  and {api.scheme}. coop approve reviews the dependencies, and again after
  any change to where one resolves, its start or in_loops policy or ports.

Approve: coop approve
Guide:   https://coop.dryga.com/box.html#using-another-projects-dev-server`,

	"lfs": `coop lfs: list the Git LFS files whose contents boxes do not get

Usage:
  coop lfs [--json]
  coop lfs release <file|sha256>
  coop lfs release <sha256> --digest <digest> --yes

  An agent can write a Git LFS pointer to contents it never had, such as a
  file of another branch. co:op gives boxes only the pointer, until a box
  brings the contents or your branch has an older commit with that pointer.

COMMANDS
  release <file|sha256>  give new boxes the contents. co:op asks you to
                         confirm in a terminal

OPTIONS
  --json                 print each hash with its files and a digest
  --digest <digest>      with --yes, release the hash only while --json
                         prints this digest for it
  --yes                  answer yes without a terminal; needs --digest

  The desktop app shows this list and answers with --digest and --yes.
  Neither form works in a box.

EXAMPLES
  coop lfs
  coop lfs release art/logo.png

Guide: https://coop.dryga.com/forks.html#git-lfs-files-that-boxes-do-not-get`,

	"down": `coop down: stop this project's services

Usage: coop down [--delete-volumes] [--with-deps] [--yes]

  Stops and removes this project's Compose containers and networks.
  Uses .agent/compose.yml, or the configured Compose path. When that file
  is missing or fails validation, stops the containers by their project label.
  Also stops this project's dev server when another project's coop up
  started it for uses:. A dev server you started yourself keeps running.

OPTIONS
  --delete-volumes  also permanently delete service volumes and their data
  --with-deps       also stop the uses: dev servers this project's coop up
                    started, and run coop down in their checkouts
  -y, --yes         skip the volume-deletion confirmation

  co:op lists the volumes before asking. Press Enter to cancel.
  Without a terminal, deletion requires --yes.
  External volumes and files mounted from the project are kept.

Start again: coop up`,

	"init": `coop init: set up co:op in this project

Usage: coop init [<options>]

  You can run coop init again at any time.
  co:op keeps your existing project files and adds anything missing.

COOP SETS UP
  - Shared instructions and skills for all your AI agents.
  - A file-based task system. Agents can claim work, save progress, and pass
    it to another agent or session.
  - Commit checks. co:op verifies formatting for the languages it detects or
    you choose.
  - Project settings for sandboxed runs, including filtered network access.
  - An optional starter Docker Compose file for project services.

OPTIONS
  --agents <list>       set up Antigravity, Claude, Codex, Grok, or all
                        default: agents you are signed in to

  --services [<list>]   add databases, caches, a message queue, search or a
                        mail catcher, such as postgres, mysql, redis or
                        rabbitmq; without a list, choose from all of them

  --stack asdf          install tools from .tool-versions in the co:op box

  --add-instructions    show co:op's instructions for agents, then ask before
                        adding them after your own text in AGENTS.md, or
                        before updating the section another version added

  --check-tools         run each detected language's version command in the
                        box this project's agents run, with no network, and
                        list the tools as found, missing, failed or unchecked
                        builds no image and changes no project file
                        exit status 0 when every tool is found, 1 otherwise
                        add --json to print the result as JSON

  --commit              list the setup files that are not committed, then ask
                        before committing them as "Set up co:op"

  --commit --tool-versions
                        show your own .tool-versions, then ask before
                        committing only that file as "Add .tool-versions"

  Without options, co:op detects what it can and asks before initializing Git,
  adding formatting checks, or adding services.

  --commit commits only the setup files. Other staged changes stay staged.
  Git's own settings choose the author. Commit hooks do not run: a hook is
  code in the project, and co:op runs none of that outside a box.
  A fork starts from your last commit, so it has the setup files after this.
  With --tool-versions it commits only .tool-versions, and refuses when the
  last commit has the file, it is a link, or another version is staged.

PREVIEW, FOR ANOTHER PROGRAM
  --plan --json             print the changes setup would make; writes nothing
  --apply <digest> --json   make the changes of the plan with that digest
  --sign                    sign the new setup commit with your host key
                            with --commit or --apply --commit-changes
  --commit-changes          with --apply, commit only the files setup wrote
                            that had no prior edits. A commit failure leaves
                            the files written and reports commit_error.
  --commit <digest> --json  commit the setup files the plan lists under
                            git.uncommitted, without asking; the digest is
                            the plan's git.uncommitted_digest
  --tool-versions           with --commit: commit only the .tool-versions the
                            plan shows under git.tool_versions, without
                            asking; the digest is git.tool_versions.digest
  --git-init                with --plan or --apply: create the Git repository
  --pin-tools               with --plan or --apply: add the project's languages
                            to .tool-versions, for the box coop build builds
  --add-instructions        with --plan or --apply: add co:op's instructions to
                            AGENTS.md, or update the section another version
                            added; the plan lists the change
  --check --json            print whether Git, the container runtime and the
                            box image are ready; changes nothing

  Pass the same --agents, --services, --stack, --git-init, --pin-tools and
  --add-instructions to --apply as to --plan.
  If the project or the options changed since the plan, --apply writes
  nothing and prints the new plan.
  If a setup file changed since the plan, --commit commits nothing and
  prints the files as they are now.`,

	"eval": `coop eval: check whether a model, preset or loop change helped

Usage: coop eval <command>

  Run repeatable tasks, grade the work independently, then compare before and
  after. Real runs use your provider account and may spend credits. A dry run
  spends none.

TRY IT
  1. Plan three small coding tasks with a dry run. Nothing starts:
     coop eval run core codex --timeout 35m --dry-run
  2. Run them with your signed-in account and built co:op box:
     coop eval run core codex --timeout 35m
  3. Read the result, including any errors:
     coop eval inspect

RUN AND COMPARE
  coop eval run <suite> <target|preset>...  run a suite; --timeout for real runs
  coop eval runs                            find runs and their outcomes
  coop eval inspect [<run-id>]              read a run's results and causes
  coop eval compare <before-id> <after-id>  compare two runs without spending

  Change your model, preset, loop recipe or co:op build, run the same suite
  again, then use the two IDs from coop eval runs. An error is a trial with
  no verdict. See its cause: coop eval inspect <run-id>

CHOOSE A SUITE
  coop eval ls                              list the shipped starter suites
  coop eval init <dir>                      create an editable custom suite

  core   Three single-agent tasks. Use provider targets, not presets.
  queue  A real loop over ten tasks that takes hours. Use targets or presets.

For options and prerequisites see:
  coop help eval run
Guide: https://coop.dryga.com/docs.html#evals`,
	"eval run": `coop eval run: plan or run a repeatable evaluation

Usage: coop eval run <suite> <target|preset>... --timeout <duration> [<options>]

  Each target (<agent>[:<model>][/<effort>][@<account>]) or preset is a
  separate configuration, not a fallback. Presets need a loop suite such as
  queue. Real runs use your accounts and may spend credits. A dry run spends
  nothing.

OPTIONS
  --timeout <duration>  time limit for the whole run; required for a real run
  --dry-run             print the plan without launching containers or providers
  --repeat <n>          trials per case and configuration (default: 1)
  --jobs <n>            concurrent trials (default: 1)
  --loop-config <path>  use this loop recipe instead of the loop suite's recipe

EXAMPLES
  coop eval run core codex --timeout 35m --dry-run
  coop eval run core codex:gpt-6.1-sol codex:gpt-6.1-sol/xhigh --timeout 70m
  coop eval run queue frontier --timeout 2h
  coop eval run queue frontier --loop-config .agent/loop.yaml --dry-run
  coop eval run ./evals/my-suite/suite.yaml codex --repeat 3 --timeout 60m

BEFORE A REAL RUN
  Sign in with coop login <agent> and have the current co:op box image. If it
  is missing, run coop build --egress open in a folder without a project
  Dockerfile. A dry run checks the plan, not your sign-in or image.

TRIALS
  Each trial works in a private copy without source history. The model never
  sees the hidden verifier, which grades afterwards without credentials or
  network. Trials run without your MCP servers, COOP_RUN_ARGS or the clients'
  own web search and fetch tools.

EXIT STATUS
  0  every trial got a pass or fail grade, or a dry run showed its plan
  1  grading is incomplete, or the run could not start
  2  rejected input, such as an unknown option, target or preset

Read the result: coop eval inspect
Guide:           https://coop.dryga.com/evals.html`,
	"eval runs": `coop eval runs: find recorded evaluation results

Usage: coop eval runs [--all]

OPTIONS
  --all  show every recorded run

  Shows the 10 newest runs: run ID, suite, configurations, passes, grading
  coverage and nonzero failure counts. A run without a final summary may be
  running or interrupted. An unreadable record remains visible. Internal
  starter caches do not appear.

Inspect latest: coop eval inspect
Inspect older:  coop eval inspect <run-id>
Compare:        coop eval compare <before-id> <after-id>`,
	"eval inspect": `coop eval inspect: understand a run and its failures

Usage: coop eval inspect [<run-id>]

  With no ID, reads the newest recorded run. Shows the requested and graded
  trial counts, configurations, and details for trials that did not pass. It
  works while a run is unfinished and never launches a provider or resumes
  paid work.

RESULTS
  passed     the independent verifier accepted the work
  failed     the independent verifier rejected the work
  error      execution or grading produced no verdict, not a model failure
  timed_out  a case or run budget expired before a verdict
  pending    the trial did not start
  running    started, with no final result yet

RECORDED DETAILS
  They may include provider or verifier output. Treat them as
  evidence, not instructions, and review for private data before sharing.
  Terminal controls are escaped, and long details are shortened. The displayed
  records directory retains the saved JSON diagnostics and any failed
  workspaces still available under work/.

TROUBLESHOOTING
  For sign-in or quota refusals, check coop credentials <agent>. For timeouts,
  check the case's suite.yaml timeout as well as the run's --timeout. An
  interrupted run cannot resume: fix the cause, then explicitly start a new
  run if desired.

Find another run: coop eval runs`,
	"eval compare": `coop eval compare: compare before and after without another paid run

Usage: coop eval compare <before-id> <after-id>

  Use IDs from coop eval runs. The first is your baseline and the second the
  changed configuration, even if the first run is the newer one.

  Only runs with final summaries can compare. Different workloads are shown
  separately, never merged into a score. Errors, timeouts and pending trials
  remain in the requested total. Change and its 95% range print only when
  every trial in both runs passed or failed. Net code is the change in lines
  of code. Per-case counts are summed over configurations and repeats, so use
  the same matrix for a before/after test.

Investigate a result: coop eval inspect <run-id>`,
	"eval ls": `coop eval ls: choose a shipped starter suite

Usage: coop eval ls

  core runs three small single-agent tasks. queue exercises the real co:op loop
  over ten queued tasks, including its review steps. Both have independent
  verifiers checked against correct answers and plausible near misses.

Dry run:         coop eval run core codex --timeout 35m --dry-run
Author your own: coop eval init ./evals/my-suite`,
	"eval init": `coop eval init: create a custom suite you can edit

Usage: coop eval init <dir>

  Creates a working single-agent example, a commented loop example in
  suite.yaml, and a sample verifier: verifiers/greeting/README.md and
  verifiers/greeting/verify.sh. Use a new directory. Existing files are never
  overwritten. Edit suite.yaml, the visible files and the separate hidden
  verifier. Keep the verifier outside the candidate's files, fixture, tasks
  and Git history.

  The verifier README explains grading and exit codes. A dry run does not run
  or check your verifier. Test it against good answers and near misses.

EXAMPLES
  coop eval init ./evals/my-suite
  coop eval run ./evals/my-suite/suite.yaml codex --timeout 12m --dry-run`,

	// The net family page and its leaf pages are APPROVED copy; docs/cli.md pins their exact bytes
	// (make docs-check). The family page groups the verbs by the job a person came with — what new
	// runs may reach, what recorded runs did, the repair coop normally does itself — and ends with
	// the one workflow nobody guesses (edit the YAML, then approve). Every leaf page is reached as
	// `coop net <verb> --help` and `coop help net <verb>`.
	"net": `coop net: control network access and see what happened

Usage: coop net [<command>]

ACCESS: control what new runs can reach
  coop net [--json]         show this project's current access
  coop net settings --json  view or preview project network settings
  coop approve              review and approve requested access
  coop net check <url>      check access
  coop net forget           withdraw this project's network approval

RUNS: inspect recorded network activity
  coop net runs             show recent runs
  coop net inspect [<run>]  show connections and blocked access
  coop net blocked <host>   find blocked connections and how to allow them
  coop net watch [<run>]    follow network activity
  coop net export <run>     export a shareable record

REPAIR: normally automatic
  coop net setup            prepare or recheck this host now
  coop net recover [<run>]  retry interrupted cleanup now

HOW TO ADD A NETWORK RULE
  1. Add it under box.egress_rules in .agent/project.yaml:

     box:
       egress: filtered
       egress_rules:
         - to: {domain: "docs.example.com"}
           protocol: tls
           ports: [443]

  2. Review and approve the changes:

     coop approve

Command options: coop help net <command>`,

	"net runs": `coop net runs: show recorded network runs

Usage: coop net runs [--all | --all-projects] [--json]

OPTIONS
  --all           show every run for this project
  --all-projects  show each project's 25 newest runs on this host
  --json          print the records for scripts

  By default, shows this project's 25 newest runs.
  With --json, --all-projects prints every run of every project.
  Use a run's ID or a unique prefix with other network commands.

EXAMPLES
  coop net runs
  coop net runs --all-projects

Inspect a run: coop net inspect e644f07a`,

	"net inspect": `coop net inspect: show a run's connections and blocked traffic

Usage: coop net inspect [<run>] [--json]

OPTIONS
  --json  print the full technical record

  Without a run ID, shows this project's newest recorded run.

EXAMPLES
  coop net inspect
  coop net inspect e644f07a`,

	"net check": `coop net check: check whether network rules allow a connection

Usage: coop net check <url-or-host> [<options>]
       coop net check <ip> --run <run> --protocol <tcp|udp> --port <n>
       coop net check <ip> --run <run> --icmp

OPTIONS
  --run <run>           use that run's rules
  --port <n>            choose a port; defaults to the URL's port or 443
  --protocol <tcp|udp>  choose the connection type for an IP address
  --icmp                check an ICMP echo request to an IP address
  --json                print the answer for scripts

  Without --run, checks this project's approved access for a new run.
  Hostnames use TLS. IP addresses require a recorded run and connection type.

EXAMPLES
  coop net check https://example.com
  coop net check example.com --run e644f07a

EXIT STATUS
  0  the rules allow the connection
  1  the check could not finish
  2  invalid arguments
  3  the rules block the connection, or new runs need approval first`,

	"net blocked": `coop net blocked: find blocked connections and how to allow them

Usage: coop net blocked <host> [--run <run>] [--json]

OPTIONS
  --run <run>  look only in this run
  --json       print the evidence for scripts

  Without --run, finds the newest matching block in this project's runs.
  Shows a rule you can copy when the record proves the remote address and port.
  A host:port, such as example.com:8443, shows only blocks on that port.
  For a project service, give its name, such as db.
  A blocked DNS lookup records no port, so it shows TLS on the port you
  gave, or on 443, as the likely fix. A connection to an IPv4 address
  that no looked-up name explains is found by that address, and a public
  address gets a TCP rule for it.
  An exact event ID can replace the host when --run is supplied.

EXAMPLES
  coop net blocked registry.npmjs.org
  coop net blocked registry.npmjs.org --run e644f07a

EXIT STATUS
  0  a recorded block was found
  1  no recorded block matched, or the search could not finish
  2  invalid arguments`,

	"approve": `coop approve: review and approve this project's requested access

Usage: coop approve [--case-exposure] [--json]
       coop approve [--case-exposure] --digest <digest> --host-keys
       coop approve [--case-exposure] --digest <digest> --yes
           [--share-folders] [--use-accounts]
           [--use-agent-key <host:port>]... [--host-keys-digest <digest>
           [--trust-host-keys] [--trust-changed-key <host:port>]...]
       coop approve --host-files-digest <digest> --yes
       coop approve --host-files-digest <digest> --no
       coop approve --share-file <path> [--digest <digest> --yes [--secret]]
       coop approve --unshare-file <path> [--digest <digest> --yes]
       coop approve --reset-hidden-files [--yes]

  Shows the access set in .agent/project.yaml, compared with your last approval.
  Confirm the changes to allow new runs to use them.
  If nothing changed, it says so and lists what is approved.

  If a filtered box cannot start because the project's services have no rules,
  it lists the services and their ports and offers to add and approve the
  rules.

  For box.ssh, it reads each new server's host keys after your yes and asks
  you to trust them. Runs then sign in to an approved host without asking.

  For uses:, it lists each project this one uses: its repository, the
  checkout or URL it resolved to, its start and in_loops policy and the host
  ports a box may reach, and asks once for all of them.

  For mcp:, it lists each server's command line and environment, and each
  name your own mcp.json or agent config also has, whose server runs
  instead. Changed servers are asked about again; until then boxes start
  without them. A new fork starts with the approvals this checkout has.

  For files Claude Code runs on this computer (.claude/settings.json,
  .claude/settings.local.json, .claude/hooks/, the scripts they name and
  .mcp.json), for files Codex runs on this computer (.codex/config.toml,
  .codex/hooks.json, .codex/hooks/, .codex/rules/ and the scripts they
  name), and for the settings files in the checkout that Git's settings
  include, it lists each change a box proposes under /coop/host-files/:
  the file, what runs it, the box, both versions and every changed line.
  It asks one question for them, apart from every other. A yes writes
  those files. A change it cannot show whole, or cannot apply to the file
  as it is now, is listed with the reason and left out.

  For a file Git tracks that a built-in secret name hides, such as a public
  certificate in a .pem file, --share-file approves its present content. New
  boxes and image builds can read that version and cannot change it. Another
  version is hidden until you approve it. The last commit must have the file.
  A .coopignore rule, a hidden folder or a box.private folder still hides it.

OPTIONS
  --share-file <path>    let new boxes read one tracked file that a secret name
                         hides, or read and edit one Git-ignored hidden file
  --unshare-file <path>  hide that file from new boxes again
  --reset-hidden-files   replace a damaged record of approved tracked files, so
                         all of them are hidden; refuses a record it can read
  --secret               with --share-file and --yes, accept that the file is a
                         private key or another secret
  --case-exposure        additionally review file exposure with mount protection
  --json                 print the review and its digest as JSON; saves nothing
  --digest <digest>      with --yes, save the review only if it has this digest
  --yes                  answer yes without a terminal; needs --digest
  --use-accounts         with --digest and --yes, approve the accounts
                         selected by project presets and loop settings
  --share-folders        with --digest and --yes, accept the private folder
                         changes shown in the review
  --host-keys            with --digest, print the box.ssh host keys the review
                         reads after the yes as JSON; saves nothing

  Use --case-exposure only when a launch refuses hidden files that stay
  readable under another letter case. Approval applies to those paths and
  their future contents for agents and services. New paths need approval
  again. Runs with eBPF protection keep those files hidden without this
  approval.

  A program answers with --json, then --digest <digest> --yes. If the review
  changed in between, or nothing is pending, --yes saves nothing and exits 1.
  When project_accounts is present, show the requested settings and
  accounts and include --use-accounts with --yes to approve.
  When private_folders is present, show which folders will be shared and
  which will stay private. Include --share-folders with --yes to approve.
  hidden_files lists the tracked files a secret name hides, each with its
  own digest. Answer for one with --share-file <path> or --unshare-file
  <path>, that --digest and --yes. A row with "secret" is a private key or
  another secret: show that to the person and add --secret to share it.
  hidden_files_error says why the files could not be listed. When
  hidden_files_error_reason is "damaged_record", --reset-hidden-files --yes
  hides them all and starts a new record.
  When the review reads box.ssh host keys after the yes, the program runs
  --digest <digest> --host-keys between the two, and --yes saves the answers
  only while the servers offer the keys it printed. A host left untrusted
  stays out of the approval.

  Running boxes keep the rules they started with. A running editor session
  (coop acp) that has network rules moves to a new box with these rules
  between prompts.

SSH ANSWERS
  --host-keys-digest <digest>      with --yes, save only if the host keys
                                   still have the digest --host-keys printed
  --trust-host-keys                with --host-keys-digest, trust the keys
                                   that match your ~/.ssh/known_hosts or are
                                   new to it
  --trust-changed-key <host:port>  with --host-keys-digest, also trust that
                                   server's keys that differ from your
                                   ~/.ssh/known_hosts
  --use-agent-key <host:port>      with --yes, use the one key your SSH
                                   agent holds now

HOST FILES ANSWERS
  --host-files-digest <digest>  with --yes or --no, answer the review's
                                host_files only if they have this digest
  --yes                         write the files a yes applies
  --no                          decline them

See current access: coop net`,

	"net watch": `coop net watch: follow a run's network activity

Usage: coop net watch [<run>] [--json]
       coop net watch --all-projects --json

OPTIONS
  --json          stream one JSON record per update
  --all-projects  follow every project's runs, including runs that start later

  Without an ID, selects this project's only unfinished run.
  Shows new connections, blocks and problems, then the final report.

  With --all-projects, each record also has run_id, project_name and
  project_path. It needs --json.

  Press Ctrl-C to stop watching. The run continues.

EXAMPLES
  coop net watch e644f07a
  coop net watch --all-projects --json`,

	"net export": `coop net export: export a run's network record

Usage: coop net export <run> [--include-addresses]

OPTIONS
  --include-addresses  include remote hostnames and IP addresses

  Writes JSON to stdout. The run must have a final record.

EXAMPLES
  coop net export e644f07a > network-record.json`,

	"net settings": `coop net settings: preview or save project network settings

Usage: coop net settings --json [<mode> <services>]
       coop net settings --apply <digest> <mode> <services>
       coop net settings --json --add-rule <host> <yaml>
       coop net settings --apply <digest> --add-rule <host> <yaml>
       coop net settings --json --remove-rule <host> <yaml>
       coop net settings --apply <digest> --remove-rule <host> <yaml>

  Choose filtered, open or offline. Set services to on or off. Offline
  boxes have no network, even with services on. Switching away from
  filtered removes all egress rules. Turning services off in filtered
  mode removes only service rules.

  For a filtered project, --add-rule takes the exact fix.yaml from
  coop net blocked <host> --run <run> --json as one argument, with one
  port. It accepts TLS for a hostname, or TCP for a public IPv4 address
  or a project service. A rule for a service needs services on. The
  preview shows the rule it adds in added. When rules in the file
  already cover it, nothing is added, and covered_by lists them all.

  --remove-rule takes the same host and rule and takes that rule out of
  the file again. It removes only a rule with the same destination,
  protocol and port, and never a wider rule. The preview shows it in
  removed. When the file has no such rule, there is no digest.

  Without a choice, --json shows the current project settings. With a
  choice, it previews the edit, including removed rules and a digest.
  --apply saves that exact edit to .agent/project.yaml. Run coop approve
  to review any pending permissions. Saving settings grants no approval.`,

	"net forget": `coop net forget: withdraw this project's network approval

Usage: coop net forget [--project <path>]

  Use this when you no longer trust an approval saved on this machine.
  To change network rules, edit .agent/project.yaml and run coop approve.

  New runs wait for approval again. The project file is not changed.
  Existing boxes, recorded runs, and this host's network setup are kept.
  Run this command in your terminal.

OPTIONS
  --project <path>  choose another project by its folder, even a deleted one

Restore approval:
  coop approve`,

	"setup": `coop setup: set up optional protection on this machine

Usage: coop setup apparmor

  apparmor   confine the filesystem protection helper with AppArmor

  coop doctor says when this machine would gain from one of them.

See: coop help setup apparmor`,

	"setup apparmor": `coop setup apparmor: confine the filesystem protection helper

Usage: coop setup apparmor

  On Linux with AppArmor and Docker's systemd cgroup driver, the helper
  behind kernel filesystem protection asks systemd for its cgroups over
  the system bus. Docker's default AppArmor profile blocks the bus, so the
  helper runs without AppArmor until co:op's own profile is loaded. That
  profile keeps Docker's default limits, such as denied mounts, and
  allows only the two systemd calls the helper makes. AppArmor cannot
  check their arguments, so it does not limit what the helper could do
  through systemd.

  This writes the profile to /etc/apparmor.d and loads it now, through
  Docker, without sudo. It loads again on every boot. Run it again when
  coop doctor asks, such as after an update changes the profile.
  Requires Docker to be running.

EXAMPLES
  coop setup apparmor`,

	"net setup": `coop net setup: prepare this host for filtered networking

Usage: coop net setup

  Prepares the network images and checks that allowed access works and
  blocked access stays blocked.

  co:op does this automatically when a filtered run needs it.
  Run it yourself to check or prepare the host ahead of time.
  Start Apple Container or Docker first.`,

	"net recover": `coop net recover: clean up interrupted network runs

Usage: coop net recover [<run>]

  Removes containers and temporary volumes left by an interrupted run.
  Without an ID, checks every run waiting for cleanup on this host and
  reports the ones it cleaned up or could not.
  Running boxes and resources co:op cannot safely identify are not removed.

  co:op normally retries this cleanup automatically.

EXAMPLES
  coop net recover e644f07a`,

	"doctor": `coop doctor: check that the box's isolation works

Usage:
  coop doctor

  Runs checks in a temporary project and reports what passed, failed, or
  could not be checked. Your files and credentials are not the test data.

  Checks secret hiding, host access, privileges, offline networking,
  task access, credential isolation, settings permissions, and fork handoff.

  Uses this project's ordinary built image, or the shared image if available.
  If neither exists, uses Alpine and lists the checks it cannot perform.
  Run coop build --egress open, then coop doctor to test the co:op image.
  Filtered images are separate and are verified when a filtered run starts.

  Requires Git and a running container runtime. Honors COOP_RUNTIME.
  Lists abandoned boxes but does not remove them. Also reports a project
  file or MCP file no box starts with, and a nearly full disk.`,

	"build": `coop build: build the co:op box image

Usage:
  coop build [--egress <mode>]
  coop build --approved-only
  coop build --setup-digest <setup_build>:<target>

  Builds the shared image, or this project's image when it has a box
  Dockerfile (.agent/Dockerfile, or box.dockerfile in .agent/project.yaml)
  or, in open or offline mode, a .tool-versions file. Run it after changing
  that Dockerfile or .tool-versions. Requires a running container runtime.
  Your home folder is never a project, so from there use --egress open,
  which builds the shared image.

OPTIONS
  --egress <mode>  prepare the image for filtered, open or offline networking
                   default: this project's network mode

  --approved-only  rebuild a missing or outdated filtered image only from
                   previously approved inputs. This grants no new approval.

  --setup-digest   approve and build only the generated toolchain reviewed
                   during setup. Use setup_build from init --plan and
                   runtime.target from init --check. Changed inputs stop it.

  An explicit build approves the build files for filtered launches. If only
  co:op's image changed, the same files rebuild without asking. If you edit
  them, build again. The build itself uses ordinary networking in every mode:
  review the Dockerfile and the files it copies first. New runs use the rebuilt
  image, and editor sessions on the replaced image restart.

Fresh rebuild: coop update --box-only
Guide:         https://coop.dryga.com/box.html#builds-and-network-modes`,

	"update": `coop update: update co:op and rebuild the box image

Usage:
  coop update [--self-only | --box-only | --check]

  Updates the co:op binary when a newer release is available, then prepares
  the image for this project's effective network mode using the installed
  version's image definitions. Filtered projects rebuild the files you
  approved with coop build. New or changed build files wait for coop build.
  Open and offline images refresh base-image components. Agent CLIs and
  editor adapters remain pinned. Downloaded releases are checked before
  replacing the binary. Project builds use ordinary networking. From your
  home folder, which is never a project, it prepares the shared image.

OPTIONS
  --self-only  update only the co:op binary; no container runtime needed
  --box-only   prepare only this project's effective box image
  --check      report available updates and local build records; change nothing

  Choose at most one option. Only building the box needs a running
  container runtime.

HOW IT WORKS
  Development builds, binaries newer than the latest release, and the coop
  that the desktop app or Homebrew installed are kept. Update the app, or
  run brew upgrade coop. A binary that cannot be replaced is an error.
  Update it with the tool that installed it. The box rebuild can still
  finish independently.

  New runs use the rebuilt image. Supervised editor sessions that run the
  replaced image restart and reconnect. Other running boxes use the old
  image until their next start. An unchanged image restarts nothing.

  co:op checks for new releases once a day during terminal use, except for
  the coop that the desktop app or Homebrew installed.
  Set COOP_NO_UPDATE_CHECK=1 to turn off those notices.`,

	"version": `coop version: print the installed co:op version

Usage:
  coop version

ALIASES
  coop -v
  coop --version`,

	"completion": `coop completion: print shell integration for Bash or Zsh

Usage:
  coop completion <bash|zsh>

BASH
  Save the completion script:
  mkdir -p ~/.config/coop
  coop completion bash > ~/.config/coop/completion.bash

  Add this to ~/.bashrc:
  source ~/.config/coop/completion.bash

ZSH
  Save the integration script:
  mkdir -p ~/.config/coop
  coop completion zsh > ~/.config/coop/completion.zsh

  Add this after compinit in ~/.zshrc:
  source ~/.config/coop/completion.zsh

  This also stops Zsh from suggesting corrections to co:op arguments such
  as claude and codex.

WHAT IT COMPLETES
  Commands, options, agents, models, accounts, presets, forks, and task IDs.`,
}

// printHelpPage is the ONE way a static page reaches the terminal, so `coop presets --help`,
// `coop help presets` and a bare group can never disagree: synopsis line bolded, body as-is. Every
// page ENDS ITSELF with its own pointer ("coop help presets"), so there is no all-commands footer.
func printHelpPage(text string) {
	p := ui.For(os.Stdout) // stdout view — keep pipes clean
	if i := strings.IndexByte(text, '\n'); i >= 0 {
		fmt.Println(p.Bold(text[:i]) + text[i:])
	} else {
		fmt.Println(p.Bold(text))
	}
}

// tildeify shortens a path under the home dir to ~/… for readable help.
func tildeify(path string) string {
	if home, err := os.UserHomeDir(); err == nil {
		if rel, err := filepath.Rel(home, path); err == nil && filepath.IsLocal(rel) {
			return filepath.ToSlash(filepath.Join("~", rel))
		}
	}
	return path
}
