# coop-gui

A desktop window onto co:op, built on [GPUI](https://gpui.rs). It shows what the `coop` on this
Mac reports: what is running, what waits for a person, each project's task folders, what each box
reaches on the network, the containers co:op runs, and how much of each account's limit is used.

The desktop app has its own Rust build and checks. The Go release builds the CLI separately.

When co:op restores a project at launch, it starts that project's Super Agent in the
background if there’s enough disk space. If you left **All projects** selected, co:op skips
this step. Opening the drawer reuses the session or starts one on demand. If the box idles out while the
drawer is open, typing starts it again. Drafts stay local until you send them.
In a task conversation, typing starts the box for that task. Opening the task alone
starts nothing. If the task belongs to a fork, sending uses the fork's conversation.
The drawer and a task's panel have the same row over the message box: **Agent**, the agent
and model pickers, the options and the context meter. Choose **Start fresh** in the meter’s
card to leave earlier messages on screen but out of the new conversation. The new session
can reuse the idle box. The button beside the meter stops an idle agent.
Arrows to the previous, next and newest message show at the conversation's lower right
when there is one to go to. Drag the small handle on the drawer's top edge to resize it.
It always leaves the page 240 points: a shorter window draws it shorter, and a taller one
gives back the height you chose.
Open **Background work** in the bottom bar and click the agent’s startup to see the time
spent on each step. **Show its output** opens the startup log. In the conversation, use
**Logs** or **Build log**.
A fork has its own log even while the parent project is building. After 20 seconds on one
step you can cancel the start. co:op keeps an unsent message with its attachments for editing
or retry. If delivery was possible but unconfirmed, read the conversation before sending again.

After the first prompt goes out, co:op can warm one other signed-in provider in the
background. It favors a provider you have used recently. The desktop allows two parked
boxes across projects and releases spares under memory pressure or after ten idle minutes.
Use `COOP_ACP_WARM=0` to turn warming off. The active Super Agent stops after 30 idle minutes by default.
The desktop allows five launches at once. Only one can be a background warmup,
leaving room for four interactive starts. Project builds run one at a time.
Interactive starts have priority over spare agents and queued automatic builds.

Changing provider, model or effort can reuse the open session's supervisor. A provider
switch waits for the new session to report its settings before the prompt goes out.
Account changes, presets, resets and unsupported controls can require a fresh session.

Super Agent and direct task chats share one background helper across Docker projects to check for
interrupted runs. It starts on demand and exits with the app. Each project keeps
its own ACP worker, conversation, permissions and services.

In model menus, "· default" marks the model configured for that provider; the closed
picker shows its name alone. Selecting that row follows the setting as it changes. **Auto** lets
the provider choose when co:op has no configured model to show. A checkmark
shows your current selection.

In Super Agent or automatic review, open the sliders beside the model to choose **Speed**.
Codex supports Standard, Fast and Ultrafast on eligible models and accounts. Claude offers
Fast where available. Faster responses can use more credits. Each picker remembers its own
choice for the project. Changing the model or account resets speed to Standard.

## Run it

```sh
gui/run            # this Mac's real state
gui/run --demo     # simulated data, so every view moves
```

`run` builds the app, wraps it in `target/co-op.app` and opens it. Choose the data source at
launch. A demo window says **Simulated** beside its page title. It runs its own sample loops
and skips the real project, account, network and container readers.

| Key | Does |
| --- | --- |
| ctrl-1 to ctrl-8 | Overview, Needs you, Tasks, Review, Loadout, Network, Boxes, Accounts |
| cmd-[ and cmd-] | Go back and forward |
| cmd-j | Ask the project agent |
| cmd-p | Go to a project, fork, task or command tab by typing, or run a command |
| cmd-shift-n | Open the next thing that needs you, in the Needs you page's order |
| cmd-n | New task |
| cmd-return | Send the typed answer from the answer field, or approve the open request's first question while no other text field has the keyboard |
| cmd-f | Put the cursor in the page's search field (Tasks, Review, Diagnostics, network activity) |
| cmd-r | Read the projects in view again, and the project whose tasks a chosen worktree shows |
| cmd-o | Open a project |
| cmd-, | Settings |
| cmd-/ | The shortcut guide, read from these bindings |
| cmd-shift-u | Go to the next unviewed file, then the next outstanding inline comment |
| cmd-\\ | Hide or show the Review list |
| Left, Right on a chart or a row of marks | With the keyboard on the throughput chart, a timeline row's commit marks or the release labels (each is one Tab stop): the mark before or after, with its card shown |
| Up, Down, Return on the drawer's top edge | The edge is the drawer's first Tab stop: a taller or shorter drawer, and Return resets its height |
| Option with an arrow, `[`, `]`, Return, Shift with an arrow | In the screenshot viewer: move a zoomed picture; move the divider of a comparison in one pane; Return puts a comment box on the picture that the arrows move and Shift with an arrow sizes, and a second Return starts the comment |
| Space, shift-space | With the keyboard on the Tasks board or the Review list: pick the card the arrows are on or the changed file the diff shows; with Shift, every card from the last one picked to it, or every file from the last one clicked |
| alt-up and alt-down | With the keyboard on a project in the sidebar: move the project one place |
| Up and Down, Return | In a diff: move between lines, comment on the line |
| shift-up and shift-down, cmd-c | In a diff: select more lines for one comment; copy the selected lines, or the line the keyboard is on |
| Up, Down, Page Up, Page Down, Home, End, Return | With the keyboard on a log (the console, a fork's output, a container log): scroll it; Return puts a caret in its text, and Escape comes back to the log |
| Tab and Shift-Tab | Move focus forward and backward. A button that cannot be pressed takes focus too and shows why under it, or above it at the window's bottom edge. A list scrolls once to show the row focus lands on; a click does not scroll it |
| Return or Space | Activate a focused button |
| Up and Down | In an open menu, move to the row above or below. Otherwise choose the row above or below in the Review list, the Tasks board or Needs you, or in the sidebar after a click in it; a click in the page or a side panel gives them back. The chosen row scrolls into view. A Review row or a task opens as it is chosen. In Tasks → Screens they choose the view before or after, its before and after pictures, across tasks; in the viewer opened from there they show those pictures, both sides at once. In another viewer they go to the previous or next change |
| Return | On Needs you, with no button or field focused: open the need chosen with Up and Down. In Tasks → Screens: open the chosen pictures in the viewer, compared |
| Escape | Dismiss a menu, editor, selection, viewer or confirm card. In the agent drawer or the console, the first Escape leaves the text field and the second puts the drawer away |
| Left and Right | The previous or next screenshot in the viewer |
| cmd-up and cmd-down | The previous or next change in a comparison with Differences on |
| Return | In the viewer, with Differences on: open the comment form on the change chosen with cmd-up and cmd-down. A click on a marked change does the same |
| cmd-=, cmd-minus, cmd-0 | Zoom in, zoom out or fit a screenshot |
| cmd-w | Close the open sheet, menu, panel or bottom tab; with none open, close the window |
| cmd-m, cmd-q | Minimize and quit |

Hold Control to see the keys for each panel. Turn on **Show keys in the bottom bar** in
**Settings → Keyboard** to see up to four shortcuts while you use the keyboard. A mouse
press hides the line. The first time you press Tab three times in
a row, a note names Control-Tab and the key list. The shortcut guide's first group, Moving around,
lists the keys that work in every part of the window. `src/keys.rs` holds the one table all three
read.

The menu bar has File (New Task, Open Project, Close), Edit (Undo, Redo, Cut, Copy, Paste, Select
All, Find), View, Window (Minimize, Zoom) and Help (Keyboard Shortcuts). A shortcut without Cmd
never fires while a text field has the cursor, except Tab, Escape and the arrows, which the field
takes first when it has a use for them. Cmd-W on a busy Super Agent tab stops the agent only when
pressed again within 6 seconds. A confirm card takes the keyboard when it opens: Cancel on a card
that destroys work, the confirm button on a merge or push. When it closes, focus goes back to the
button that opened it.

The rail lists every project and, under each one, the agents running in it. Click a project or an
agent to narrow every page except Accounts to it. "All projects", or the × beside the name in the
header, widens it again. "All projects" stays above the list as the list scrolls. On the Network page a click on a box in the diagram narrows to that box.
A project lists up to six agents. Past that it lists five, the open one, the ones that wait for you
and the loops and forks first, and a **+N more** row lists the rest in place until **Show fewer**.
The bar at the foot of the window has a tab for each command and agent conversation. Tabs that do
not fit, even narrowed, are listed under **+N more** at the end of the bar; the open tab always
shows. Each tab's mark tells its state by shape: a breathing ring while it works, a filled cyan dot
for an unread reply, a red alert after a failure. **+N more** shows the mark of what it hides,
a failure first, and counts failed tabs in words, as in "+5 more · 1 failed".

Git history is read for up to 40 projects: every project you added, every one with a box running,
then the ones coop ran in most recently. The rest show their coop status, and a project's history
is read once you open it, as are the last three you opened.

Menus and popovers fade in and rise 4 points over 160 ms, as does the toast (8 points); a
confirm card fades in; a side panel slides in from the right edge and the drawer slides
up over 200 ms. Closing and page switches are instant. A menu that would run past the window's
right or bottom edge moves left or up to stay 8 points inside it, so every row can be reached.
A fork's tabs on the Review page mark checks that passed with a check, failed with an x and
need a look with a warning sign.

With Reduce Motion on in macOS, or while the window is not the active one, every animation holds
still: a working mark keeps one ring, loading text and map dots rest, a toast comes and goes
without a fade, and menus, panels and the drawer open fully drawn. A `--shot` window is never the
active one, so its pictures show the settled form.

Switching pages restores a maximized conversation to its usual height. Changing projects
clears selections and pending confirmations from the previous project. A hidden New Task
draft keeps the project it was started in. × closes the form and keeps the draft on the board.
**Discard draft** in the form, or × on a draft's card, asks first when anything is typed, in a
confirm card that names the draft: **Cancel** has the keyboard, so Return or Escape keeps the
draft, and only **Discard draft** throws it away. An empty draft goes at once.

In a long text field, Up and Down follow the displayed rows. Hold Shift to extend a
selection or drag past the edge to scroll. Scrolling away from the caret leaves it in
place until the next edit or movement.

A running agent's facts are one pill with sections: the kind of run with its step (three pips
for work, gate and review), the roles its preset gave it, and the agent and account in words,
such as "Claude · work". Rest the pointer on a section to read what it means; the last one names
the model and effort ("Model fable-5.2, effort high"). Under it, a task with subtasks shows the
one the agent is on and the count ("Cover the failure path · 3 of 5"), with the file it last
touched in the tooltip; other runs show what they did last. Overview, the timeline, the agent
card and a task's running line all use this text.

A role's name is whatever its preset calls it, so the name never picks an icon. The icon is the
role's mode, which coop defines: an eye for `consult` (it reads and answers), a pencil for
`delegate` (it may edit files). The name is in the tooltip, with the role's model, and it shows
beside the icon while that role works.

On the Overview, each of the four figures at the top opens the page behind it: Boxes, Needs you,
Review and Network. A project with nothing running, waiting or shipped yet shows no figures,
and its Running panel offers **New task**. A problem notice, such as a stopped container runtime or a status that could
not be read, sits directly under the figures, above the panels. A need that came after the
window's last input of its previous run has a small bright dot on its icon, on Overview and on Needs
you, until the person opens it, by its row, its button or Return; opening it reads it, whether or not
the need is settled. A group's row has the dot while any need it holds is unread. A need with no
time never has the dot. A live window keeps only the time of its last input, at most once a minute
and when it goes behind, in `~/.local/state/coop-gui/last-active.txt`, and keeps the needs it opened
in memory only; it reads nothing new and asks no model or outside service. The Running panel lists first the
runs that failed, whose task is blocked, or whose task has not changed for two hours, each with
the reason, then the rest. The Tasks timeline shows
when the queue empties. Every count
of what needs the person, on Overview, Needs you and the sidebar, counts the rows Needs you lists:
two questions on one task are one row. The Network panel
counts what waits for an approval and the sites that were blocked, above a small traffic chart.
When this Mac loses its network, a notice on every page says **This Mac is offline** and that
agents wait until the connection returns. The window learns it from the routing table when macOS
says that it changed, without asking any outside service. While offline, running agents read **Waiting for the
network** in place of a stall, and the usage, sign-in and connection-error notices stay quiet; when
the connection returns, everything is read again.
When the disk that holds the projects or the container runtime's data has less than 10 GB free,
Overview's notice and a Needs-you item say **This Mac is low on disk space: N GB free. Agents stop
when it fills.** Their button, **Open storage settings**, opens the Mac's storage settings. The
window reads the free space from the file system once a minute and the warning clears itself when
there is room again. co:op deletes, prunes or cleans nothing to make room.
The Account limits panel lists the four accounts nearest to stopping work: an
account that is signed out first, then the fullest limits. A signed-out account's line says
**Signed out** and has a **Sign in** button.
Each other line shows the one limit that account will reach first and when it resets. Point at a line to read all of that account's limits,
or click it to open Accounts. The scope does not narrow this panel, because accounts belong to
this Mac and not to a project.

cmd-p, or **Go to…** in the View menu, lists every project, fork, command tab and task, done tasks
and backlog ideas included, under a filter field. Typing narrows the list to the items that hold
every word typed, in their name, project or ID; names that start with the text come first. Return
opens the first row, and Up and Down move to the others. The list draws 50 rows and counts the
rest.

To choose the projects yourself, pass their paths: `gui/run ~/Projects/os/coop ~/Projects/emisar`.
Without paths, the window follows the projects known to co:op and the folders you add or hide.

## First launch and a new project

A Mac where coop knows no project opens on a welcome page with four buttons: **Open a project**
(cmd-o, or drop a folder on the window), **New project**, **Clone from a URL** and **Try a demo project**. The demo opens the simulated
data in the same window, and **Leave the demo** at the bottom of the sidebar returns.

**New project**, also in the menu of the sidebar's **+** beside **Open a folder…**, asks for a
name, the folder it goes in (only through the system's folder picker) and, optionally, what you
want to build. The full path shows before anything is made. A name is one folder's name: an empty
one, or one with `/`, `\`, `:`, `..`, a leading `-` or a line break, leaves **Create** disabled
with the reason on hover. For a folder with files, choose **Open existing project** or
**Choose another name**. Existing files stay intact. **Create** uses an empty folder or makes
a new one, then opens setup with Git selected. Setup creates the repository along with the files.
Text in the last box
opens New task with it, as the task's context, once setup finishes and lists the project, in place
of the setup task, which is still filed. In the demo nothing is made: Create says what it would do.

**Clone from a URL**, also in the sidebar's **+** menu, is the same form with an address first and
no idea box. Only `https://`, `ssh://` and `user@host:path` addresses pass; a local path, `file://`,
`ext::`, any other transport, an address that starts with `-` or holds a password or token is
refused with the reason under the field. The name is optional and defaults to the repository's.
Clone makes a new, empty folder inside the one chosen in the picker, never an existing one, and
runs `git clone --no-recurse-submodules -- <address> <folder>` as an argument list with the app's
pinned Git settings (no hook runs, no submodule is fetched) and only https and ssh allowed. Git
cannot ask for a password: it uses the sign-in this Mac already has. The page shows Git's progress
line and the time, with **Stop** (a second press stops it). A failed or stopped copy removes the
folder it made and says why, with **Try again** and, when the server refused access over https,
**Open the address**. A finished copy opens as a project and goes to its setup. In the demo nothing
is cloned: Clone says what it would do.

Opening a folder co:op has not set up shows the setup page. A folder that is already set up joins
the project list at once. The first project's setup has the window to itself; while another
project is set up the sidebar stays with the projects already there and what waits in them, and
going to one of its pages leaves the setup (a build keeps running in the bottom bar's background work). The folder being set
up is the sidebar's selected row, marked Setting up, until setup finishes or is left. The page has five lines at every stage, and a line's title never
changes: its mark (done, to do, running, problem) and its sentence say where it stands. More
than one thing on a line, such as setup files that are not committed under Project files, sits
under its first sentence with its own buttons, and the mark is the most urgent one's. The main
button follows the first unfinished step and has the same label as that line's button; while no
runtime is found it is **Choose a runtime**, which moves to the line's Get buttons and picks none.
The page keeps one width at every stage, so nothing moves when the files open.

| Line | Ready when | The button |
| --- | --- | --- |
| Git repository | Git is installed and the folder is a repository | Installs Apple's developer tools, or creates the repository together with the files |
| Container runtime | Apple Container with co:op's network filters or a Docker daemon answers | Starts Apple Container or the installed Docker app, or offers each runtime's download page |
| AI account | One agent is signed in | Runs `coop login <agent>` in the panel at the bottom |
| Project files | `coop init --plan` has nothing left to write | Shows the proposed files, then writes and commits the reviewed changes |
| Sandbox | The images agents run in are built and the project's tools were found in them | Builds the client image, then the project's image, then checks the tools: one phase after another on the line, with one progress bar |

On Apple silicon with macOS 26 or later, install Apple Container 1.7.1 or a newer
1.x release. You can use the desktop app without Docker or Compose. Choose
**Start Apple Container** if its service is stopped. When both engines answer,
co:op prefers Docker. To use Apple Container, choose it in **Settings** and
select **Restart to apply**. Boxes and logs follow the same choice.

The page asks `coop init --check --json` every few seconds, so installing or starting the runtime
elsewhere moves it on by itself. **Review the files** shows the setup plan: one sentence on what
co:op adds, what each change outside the files does (co:op's own words, with paths, on hover), and the
files folded under what they are for, such as the agents' instructions, the check before each
commit and the task folder. No file is open until one is pressed. If the project has
its own AGENTS.md, **Preview the change** shows exactly what co:op can add or update. Accept the
change to include it in the first write, or cancel to keep your file. A different change to
AGENTS.md needs a new review.

**Commit the files** applies the plan by digest. If the project changed, co:op shows the new
plan first. The local commit includes only the reviewed files co:op wrote. Files with earlier
edits, including untracked files that already existed, stay out of it. Other staged changes
stay staged. co:op signs the commit with your host Git key. If Git cannot sign, the files
stay on disk. Check your global signing settings and retry the commit from setup.

When co:op generates a toolchain Dockerfile, **Commit the files and build** also approves the
displayed build inputs. The build runs with ordinary network access. A changed recipe,
tool version, build context or runtime requires a new review. Existing custom builds keep
their own approval step. As soon as the sandbox is ready, co:op checks the project's tools
without network access. **Check again** retries an unsuccessful check.

When the box Dockerfile copies a `.tool-versions` the last commit lacks, a fork's box cannot be
built. **Commit the tool versions** on that line shows the file as the commit would hold it, and
**Commit this file** runs `coop init --commit <digest> --tool-versions --sign --json`: one commit with
only that file and no commit hook. co:op refuses a file that changed since it was shown, a link,
and another staged version of the file, and the page shows why. It offers only a plain text file
of at most 64 KiB and 500 lines with no control or invisible character, so the preview shows every
byte, and the commit records it as a plain file, never an executable one. Other staged and
unstaged changes stay as they are.

When the tool check finds a tool missing that coop can pin, **Fix missing tools** reads
`coop init --plan --pin-tools --json` and shows each file that changes, in the setup review's file
list and viewer, and the sandbox build that follows. Nothing is written before **Change the files and rebuild**. Then the app applies that
plan by its digest, runs the build coop names for the project's network mode, and checks the tools
again. The fix is done only when that check finds every tool, and the page shows the versions they
print. A build or tool check that was running before the fix's own does not count: the fix waits
for it, then runs its own. The fix leaves any pending AGENTS.md change to the setup review. A project that changed since the preview gets the new changes shown for a new yes. A tool
coop cannot pin, a custom image, a failed build, and a tool still missing after it each stop the
fix with what to do next. While **Fix missing tools** can be pressed, the footer's **Open the project**
is a plain button, so the page has one filled one.

No setup line tells you to run a command: each problem has a button. The commands coop names
next for a tool become buttons: **Build the sandbox again** for a build, **Start Apple
Container** for its start, and **Run the fix** for any other list. Run the fix runs the commands
in order, each as its own argument list, in a tab below, and stops at the first that fails; its
tooltip names them. A command written for a shell (a redirect, a pipe, a variable or a
placeholder such as `<version>`) is never run; the line says in words what to change. A runtime
that is missing, too old or not running offers its download page or its start, and a check of
the Mac that failed offers **Check again**.

Each long build on the Sandbox line (the client image, the project's image, the rebuild of a tool fix)
shows its step, how long it has run, and a bar across its line, with **Show the build** and
**Stop the build**. Stop asks once and stops on a second press within 6 seconds. It ends the
command this page started, and what that command started, and its row in the background work keeps the output. The line
then says the build was stopped and offers **Start again** (a tool fix offers **Try again**).
Back leaves a running build running in the bottom bar's background work, and its tooltip says so.

When first setup finishes, the app files the task **Verify this project in the co:op box**
and opens it on **Tasks**, with its Run button as the main action. Run it when ready. Its [coop-setup skill](../.agent/skills/coop-setup/SKILL.md)
guides the agent through the project's own checks and a smoke test for each component.
Only a web UI needs a browser screenshot. If the existing setup passes, the agent records
the results and finishes without a commit. A required rebuild or approval pauses the task
with the host action and checks still to run.

Use **Copy a setup prompt for your agent** (it reads Copied for two seconds) to get help with a project's toolchain, services or
network requirements. Paste the message into your coding agent. It includes the
[setup guide](../skills/coop/references/setup.md), project folder, path to `coop` and your
selected options. The agent can work offline without installing a skill. It shows you one proposal: the file
changes, the box image, checks, dev server and loop reviews it will add, and the commands it
will run. After your approval it builds the box, runs the project's checks in it and commits
the setup. Access approvals, logins and pushes stay with you: when the setup adds network
rules or services, the agent pauses once and asks you to run `coop approve`. If the plan changes before
it can apply it, you get the new plan to review.

## The app as it ships

`make desktop` builds `gui/target/dist/co-op.app` without opening it. The app carries its own
`coop` and history reader beside its binary and runs those, whatever `coop` is on the PATH. A
released app that has lost one of them says to download the app again. It never runs a same-named
program from somewhere else. `coop update` run from the app's coop changes nothing and says to
update the app.

| Target | Does |
| --- | --- |
| `make desktop` | Optimized app, signed ad hoc for this Mac |
| `make desktop-install` | The same app, put in `/Applications` in place of the one there. `APP_DIR=~/Applications` installs elsewhere. An open app runs the new build after you quit and reopen it |
| `make desktop-test` | Unit tests, the window self-test, and a packaged app that checks its own version, signature and macOS floor |
| `make desktop-dmg` | The disk image with an Applications shortcut |
| `make desktop-release` | Signs with a Developer ID, notarizes, staples and verifies. Needs `VERSION=vX.Y.Z`, `CODESIGN_IDENTITY`, and `NOTARY_PROFILE` or the three `NOTARY_KEY` values |

The app needs macOS 13 or later on Apple silicon. Its version is the release's, and its build
number is the commit count, so it grows with every release.

**Settings** (⌘,) has three pages, General, Keyboard and Dictation. The search finds a
setting on any page.

**Loadout → Presets** lists your own presets and each project's. Each one is a lead agent and the helpers it
can call. Choose the agent, model, effort and rights of each. Open a row for its texts, **When to
call it** and **Instructions**, and for its fallbacks. **Save** writes `preset.yaml` and the prompt
files, and keeps your comments. If the files changed since you opened the preset, Save writes
nothing and says so.

For the lead or a Codex helper, choose an account beside the model. The agent menu also lists
OpenRouter and other servers you’ve set up. **Join the lead** uses the lead’s client and account.

**General** sets the Super Agent idle timeout to 10, 30, 60 or 120 minutes.
The countdown in Boxes follows that choice. Selecting Docker or Apple Container
checks the installation before saving it. If the check fails, co:op keeps the
previous choice. A restart stops services the app started. After restarting,
open **Boxes** to start Apple Container if needed. To follow your co:op configuration
again, pick **Default**, quit and reopen the app from Finder. The runtime preference
applies to the desktop and its commands, leaving commands in your terminal alone.

**Updates.** The released app uses [Sparkle](https://sparkle-project.org) to check on
launch and every four hours. Turn checks off in Settings or check manually from
**co:op → Check for Updates…**. An **Update available** row in the sidebar, under the
pages, opens the offer. **About co:op** shows the app version, build and a link to release notes.

Downloads and idle restarts are off by default. Enable downloads to install on quit,
or choose **Install update** (marked **Ready**) in the sidebar once a download is ready; the app restarts. You can
also enable **Install when idle**. co:op then waits for a minute in the
background with no active agents, services, commands or queued messages in any project.
If it cannot confirm that work has stopped or save drafts, the update waits.

The package pins Sparkle by version and checksum. The feed at `SUFeedURL` uses
`appcast.xml` from the latest public GitHub release unless `SPARKLE_FEED_URL` overrides it.
Only updates signed for the bundled `SPARKLE_PUBLIC_KEY` are accepted. Builds without
the key link to Releases. `make desktop-release` with
`SPARKLE_KEY_FILE` or `SPARKLE_ACCOUNT` also writes the signed `appcast.xml` for the image. The
release workflow uploads it to the release beside the image.

`coop-gui --check-bundle` shows the app version and build, CLI, history reader and updater.
A missing companion program makes it exit 1. The packaging script runs it on every build.

**Install Command-Line Tool** in the app menu links `coop` to the app's own coop, in
a folder your login shell already searches. On a standard Mac, move co-op.app to Applications
first. macOS may ask for permission to create or remove `/usr/local/bin/coop`. If your shell
already searches `~/.local/bin`, co:op can use it without administrator access.
It never replaces a `coop` installed another way, and it refuses while the app runs from its disk
image, where the link would break on eject. **Remove Command-Line Tool** removes only that
link.

## What each page reads

The window lists known projects immediately and fills in saved snapshots while a
single watcher reads live updates. The packaged app uses its bundled co:op reader
and fetches Git history, worktrees and accounts separately. Development builds can
use `coop status --json --watch --all-projects`. Passing paths starts a separate
watch for each one. The window saves its state and drafts in the local configuration
directory.

If every queue fails to load, Tasks keeps the last readable board with a warning. On a
first read it shows that tasks are unavailable. If only some queues are readable, the
counts include those queues alone. The window retries a disconnected watcher automatically.

**Release**, beside Backlog when there is room, shows the tasks a release shipped: those named by the
`Coop-Task` trailers of the commits after the tag before it, up to its tag. **Unreleased** shows
those on HEAD since each project's newest tag, and every task a project without a release tag has
closed. The menu lists the releases of the last 180 days,
newest first, each with the task count its label's tooltip on the timeline gives. A release works
with the search and the labels in every view, and the label chips then count its tasks. A click on
a release label on the timeline picks that release. Without a release tag there is no Release chip.

In **Tasks → Forks**, **Unassigned** holds available Todo tasks. Each other column
is a fork or a draft. **All projects** shows the project under each fork name.
Use **New fork** to choose a project and name the draft. With a project or tasks
already selected, the name field opens directly. Press Return or **Create**.
The arrow beside **Start** lets you rename or discard a draft.

Drag a Todo card onto a fork in the same project, including onto another card.
Move it back to **Unassigned** to take it out of the plan. Planning reserves
nothing. **Start** checks the tasks again and launches the loop. An idle fork
keeps its saved agent or preset and resumes any paused work first. A running
fork or one under review has a fixed task list. Dropping there offers a
separate named draft. Escape cancels without moving the tasks.

To let the project's Super Agent start forks and merge them locally after review and checks,
turn on [Auto forks](../docs/forks.md#automatic-forks) in the conversation's **Quick settings**.

On the Tasks timeline, gray marks time in the queue, green marks time in progress
and yellow marks time blocked. Hover a segment for its dates and duration. The
in-progress total adds separate claims and excludes waits. Older tasks may only
have recorded loop work or no timing information.
The − and + buttons beside 24h, 7d and 30d zoom the chart, as Cmd or Ctrl with the scroll wheel
does over it, and a trackpad pinch over the chart, both about the pointer; a click on 24h, 7d or 30d returns the chart to that whole range. A label
that stands for several close releases lists them on a click, and a click on one picks it.

The toolbar keeps two rows at every width, so the board does not move when a task's panel opens:
the views, search and **New task** on the first, the labels on the second. Short of room the
search is an icon that opens the field over the row, and the Backlog chip leads the second row.
Opening a task scrolls the board to its column. Where the edge cuts a column, an arrow shows the
columns past it, and a scrollbar runs under the board. An up-and-down wheel over a column moves
that column only; a sideways one moves the board. Every scrolling area takes only turns along its
own way, and one gesture moves one area.

A search or labels that match no task show one empty state with the typed text and a button
that clears the search and the labels. An empty Todo column has a **New task** button.
A column's count is the number of cards it shows: a Todo task that waits until a later time keeps
its card, with that time on it, and is counted there.
A card says how long ago its task last changed ("now", "5m ago", "3h ago", "2d ago", and the day
from 30 days on); on hover it shows that time in full and the day the task was filed. A task with no
time from co:op shows the day it was filed. Every relative time in the app is written this way.

**Start** in the Todo column's header has agents work a project's Todo tasks one after another.
Under All projects it opens a menu of the projects with Todo tasks; one whose agents already work
says Working and cannot be chosen. While agents work, the button reads **Stop after this task**,
at the same size. Work started outside the app shows that button disabled, with the reason.

Picked tasks that cannot run together because ideas are among them show **Move to Todo** and
**Move to backlog** as buttons. **Delete…** in a task's menu, or in the picked tasks' menu, asks in
the red confirm card with the title or the count, Cancel focused; only its **Delete** button
deletes. In a backlog idea’s panel, **Move to Todo** adds it to the queue immediately.
The arrow beside it opens **Delete…**. The confirmation names the idea and lists what
will be lost. Cancel, Return on Cancel and Escape keep the idea. In a
task's panel the titles of the sections out of view stay at the top or bottom edge; a press on
one goes to that section.

Search covers the whole task archive, including cards beyond the first page. When two
queues use the same task ID, the cards show their queue and actions use that queue.
If a selection would still be ambiguous, run the queues separately.

A paragraph or list item of the open task's text has the reply mark an agent's message has, after
its last line. A press quotes it above the draft in the message box at the panel's foot and moves
the keyboard there; nothing is sent. Words selected in the text are quoted with Return or
**Reply to selection**, as in a conversation.

While a task is open, the button beside the page title (⌘\, the one that hides Review's list)
hides the board. The task's file takes its place as a page, under a switch that picks **Task**
(task.md), **Plan** (spec.md), **Log**, **State**, **Decision** or **Screens**; a file the task
does not have has no segment. **Screens** shows the task's screenshots large, a view's before and
after picture side by side. The task's panel stays on the right with its conversation and message
box. Its text and its screenshots move to the page, so the panel's first section is **Details**;
its **Subtasks** stay in the panel whichever file the page shows. A task's text, in the panel and on the page, draws what an agent's
message draws: a fenced block with its language's colours and a copy button, a ```` ```mermaid ````
flowchart, state diagram or sequence diagram as a drawing, a table, an equation between `$$`, and a line of
pictures such as `![caption](artifacts/plan.png)`, looked up from the task's folder and shown only
from inside the project's checkout. On the page a line of pictures fills the column, each at its own
shape and no larger than it is; in the panel and in a message they are small tiles. An `ask`, `actions` or `review` fence in a task file is text:
only a conversation makes those live. The button again, or
Escape, brings the board back with the task still open. With no task open the button cannot be
pressed and says why. `COOP_GUI_TASKS` step `task-page` (or `task-page=plan`) after `open=<title>`
shows it for `--shot`.

In a conversation an `ask` block is a card with each question's choices and one Send button. A choice
that the agent ends with `(recommended)` has a **Recommended** mark at the end of its row.
**Use recommendations** picks the marked choices of every question you left open; it changes no answer
you gave and sends nothing.

A blocked task's open question (the picked one when there are several) ends with its own answer
field and **Send answer**, inside the question's card. With several questions the others stay as
rows above and below the open one. The message box to the task's agent, with the agent row and
**Actions**, stays at the foot of the panel; a message there leaves the task blocked. A press on an option chooses it
(a check marks it; a second press clears it), and **Use recommendation** chooses the option the
recommendation names. The button then names the choice, as in **Send answer B**. Words typed in the
field are sent alone, or under the chosen option. Return sends too. When coop refuses the answer,
its reason shows over the field and the answer stays. The **Decision** title shows how many questions
still wait for an answer.

When a task's agent stops, its notice has the button that fixes the cause: **Open Accounts** when
the reason is a sign-in, **Start again** otherwise. Sending a message also starts it again. In the
run options a signed-out account is muted, and a press opens Accounts instead of picking it.

In **New task**, up to five projects are buttons. With more, the project button opens a list
of every project with a filter field. Projects with multiple queues show the destination beside the project.
Subprojects follow the same rule: up to five destinations, Root included, are buttons; with more,
the subproject button opens a list of every queue with a filter field, and an unavailable one is
listed but cannot be chosen.
The queue of a fork started with its own tasks folder is named by the fork coop's status reports
for it ("Fork polish-discard-history"), with its folder on hover, and the heading then reads Queue.
`fork-queue=<project>` in `COOP_GUI_TASKS` adds such a queue to the project.
A menu longer than it can show draws a scrollbar beside its rows, and a filter field stays at its
top while the rows scroll under it.
The window remembers the last queue for each checkout, including when filing a backlog
idea. If the selected queue disappears, choose another before saving.
Opening a card puts any unfinished form aside. Click the draft on the board to restore its
fields, labels and attachments. **New task** opens a fresh form. Drafts stay in this window
until you close it.

Investigating files the task in the backlog, where no loop takes it, and asks
an agent in the task's conversation to read the code and write the task's context,
acceptance criteria, approach and subtasks. The agent is told to change nothing outside the
task's folder. When its reply offers the task for todo and asks nothing, the window moves
the task there. When it asks a question, the task waits for your answer. With Backlog
chosen (**Save idea**) the idea stays in the backlog, and the
agent's reply has a button that moves it to todo. Until the task moves, its card is in Todo
and reads **Investigating**, **Waiting to investigate** or **Waiting for you**. Dropping
that card on the backlog keeps the task there. Two investigations run at a time, and one
that has not finished continues after the window restarts.

When the agent could not start, for example because the container runtime is not running,
the card reads **Waiting for you** and the conversation says why. Your next message in that
conversation starts the investigation, with what you wrote in the form.

The form asks for a title and one box, **Description**, which becomes the task's Context.
Acceptance criteria, Approach, subtasks, labels and priority are under **Details**, which stays
open or closed from one form to the next and, closed, counts the parts already written.
The main button always reads **Create task** (**Save idea** for the backlog), and the line over
it says what it does: until Description, Acceptance criteria and Approach are all written,
an agent investigates first; with all three written the task goes to Todo (or the backlog) as
written. The button's menu holds the other way, with a line on what it does. `coop tasks add`
takes the three together or not at all, so with part of them written the menu's as-written
choice is disabled and says why: the task is filed by its title, and the agent gets what you
wrote with its first message.
After the press the panel shows the new task's head and **Opening the task…** until coop lists
it, then opens it. After 20 seconds, **Task saved. Waiting for the board to refresh.** appears
with **Show the board**. The task still opens when it appears in the list.

| Page | Reads |
| --- | --- |
| Needs you | Project status, blocked decisions, account sign-in state, pending approvals and blocked hosts |
| Tasks | Project status and the selected task’s files, including task, state, log and decision text. A Git worktree chosen in the sidebar shows the tasks of the project it belongs to, and New task files there, unless the worktree has tasks of its own |
| Review | Project status, `coop fork review <name> --json`, `coop fork logs <name> --follow`, Git history and diffs |
| Loadout | Presets, skills, MCP servers, secrets and SSH keys. The last three show usage over 24 hours. Open one with activity to see the last 7 days. |
| Network | Network policy from project status, `coop net runs --all-projects --json`, `coop net watch` for live runs and `coop net inspect` for recorded runs |
| Boxes | The selected runtime lists co:op's containers and their stats. Hover over Containers to see estimated storage for saved and reclaimable checkouts across all projects. Selecting one shows the last 300 log lines and follows new output. |
| Accounts | `coop credentials --json` and `coop usage --json` |
| Overview | All of the above, `coop status --json` for the boxes running and who works in each, and `git log` for commits that carry a `Coop-Task` trailer |

The account summary averages the percentage used of each signed-in account's tightest
known limit. An unreadable limit contributes no percentage. The sidebar shows this average
unless a sign-in is needed. Then it shows how many accounts need attention, or **Signed out**
if all are signed out. Hover over **Accounts** for the breakdown.

The 30-day amounts estimate the value of
recorded requests at list prices, which a subscription covers. A signed-out account's card
says so in one notice that holds its Sign in button. Shared history counts once in the provider
and overall totals. A partial figure covers only the requests co:op could price.

## Blocked activity

On Network, click **Blocked tries** for the timeline of every try or **Blocked sites**
for the host ranking; the **By site** and **All tries** tabs switch between the two.
Clicking **Blocked** inside a run starts with that run as a filter; removing it shows
all the retained network records and SSH refusals for your selection. Select
**All projects** to see everything.
The map shows blocked connections. **By site** also counts sites the box could reach but
where a request was refused. co:op's own network checks stay out of both by default.

Search by host, agent, project, session or reason. Click a bar to narrow the
time range. Click a site or a try to open that site's panel beside the list, for the checkout
that tried; Escape closes the panel and keeps the list. A site whose checkout is no longer in
the app shows its tries instead. The
chart names its busiest bar's count above it, keeps the clicked bar bright while
the others dim, and labels a span of more than two days by whole days.
Use **Time** to reverse the order. Hover a try for its project and agent, folder, start,
how long the run lasted and its IDs. Click **Network** above the chart to return to the map.

The panel's title is the destination as an address, such as `tls://registry.yarnpkg.com:443`.
Under it the panel says who tried to reach it and, for a site on a short built-in list of
package registries, GitHub, and documentation and API hosts, what the site is. **Tries** lists
the project's tries of that site, newest first, from the kept network records and the running
boxes: the newest 8, then **Show N more**. A try opens to its time, request, coop's reason and
run.

The foot of the panel allows the destination. coop proposes TLS for a host name and TCP for a
public address the box dialed, and one line shows the protocol, host and port beside **Allow**;
hover **Allow** for the rule in coop's words. The port is a field only when coop cannot name one
port: a host tried on several ports opens with the field empty, **Allow** waits until you type
one, and only that port is asked for. Each port is previewed with
`coop net settings --json --add-rule`. A rule for an address
says that it allows every service at that address. **Allow** saves exactly the previewed
rule in the checkout's `.agent/project.yaml` by the preview's digest and opens the access
review; it approves nothing. When the file already holds the rule, the foot says access is
pending approval and **Review access** opens the review. When the file asks for more than the
request, the panel lists every covering rule and warns. When coop offers no rule, the panel
says coop's reason. **Decline** on the review that **Allow** opened approves nothing and takes
the rule **Allow** just added out of the file again, with
`coop net settings --remove-rule` and its preview's digest. A Decline of any other review leaves
the project's files as they are.
Only approval allows future runs to use it. A removed checkout's history stays
readable even when you can no longer add a rule there.

A launch agent identifies the box. Any process in it could have made the request.
Older records may lack that identity. Setup checks are labelled separately.
Only retained attempts are listed. DNS requests, TLS connections and blocked
packets have separate counters and can overlap. A dash means no reliable count
is available. The ≥ sign marks a lower bound.

## The policy on the network map

Select a project and open **Network settings** at the top right of Network.
When a checkout needs approval, the button shows the pending count.
The button stays beside a session's or a site's panel and opens the settings in its place;
it hides only while the settings themselves are open.
Choose the checkout to review its settings. Choose **Filtered**, **Open** or **Offline**; hover
each for what it allows. A review writes each destination as an address, such as
`tls://example.com:443`.
Turn off **Let agents use this project's databases and services** if the box doesn't need the project's Compose
services. Offline boxes can't reach services or the agent's provider.

Filtered mode keeps unrelated rules when you turn off services. Open and
Offline remove all filtered rules. Review the changes to `.agent/project.yaml`.
When only the displayed mode change needs approval, choose **Save and approve**
to apply it in one step. **Save only** and **Save settings** update the file
without granting access. Changed or additional permissions get their own
review in the same panel. Declining leaves the file edit in place.

The map shows what the policy allows as well as what was used. A host a box reached is filled.
A host the policy allows and nothing has used is outlined and says "Allowed, not used". With a
project selected and no box running, the map is that project's whole allowlist: what its next run
may reach.

- The map uses the rules from `coop net`. Hover over **Network settings** to see
  what new runs can reach when no approval is pending.
  The small chart behind a destination's traffic shows the last 30 seconds
  of activity across the live sessions in view.
  The menu lists projects, worktrees and forks that need approval first.
  If only one checkout is available, the button opens it directly. A project
  with missing service rules opens co:op's offer to add them. You can also
  open a request from Needs you. The panel shows
  the review `coop approve --json` prints:
  the network mode, the rules, secrets and SSH hosts added or removed, and the file access in
  coop's own display form. A range of addresses says how many addresses it reaches and whether a
  private network is among them, and a new rule for an address says what such a rule allows.
  A project service coop offers a rule for without a port gets a **Port** field and **Add this
  rule**, which adds that service's rule on the typed port to the project file and reads the
  review again. Approve runs `coop approve --digest <digest> --yes` with the digest of
  the review shown, so a project changed since then is refused: the panel's header says **Not approved**
  and a notice gives coop's reason. The panel keeps the mode and rules of the last review it read,
  with nothing to approve or change: only **Review again**, which reads a new review and digest, and
  Close lead on. When coop printed no review at all, the body says **Could not read the review**.
  `approval-refused=<project>` and `approval-unread=<project>` in `COOP_GUI_TASKS` stage the two.
  While coop reads the review the panel already has its final layout, with its controls disabled;
  while it saves, Approve shows **Approving…**. The result stays in the panel until you close it.
  Decline saves nothing. For `box.ssh` hosts, Approve first reads the servers' host keys with
  `coop approve --digest <digest> --host-keys`; the panel shows them and asks coop's questions
  about them, and the save passes the answers with the keys' digest, so it pins only the keys
  shown. A review coop answers only at a terminal (`needs_terminal`, a path that is not valid
  UTF-8) shows coop's reason in a warning, disables the settings it cannot save, and offers a
  button that runs `coop approve` in the console.
- Provider hosts carry the mark of their agent. The window asks `coop net check` about each host
  the networking guide lists for an agent, and shows only the ones coop confirms.
- With a box whose agent is known, only that agent's provider hosts are listed; a box that names
  no agent lists every agent's. With no box running, the frame says **No agent is running** and
  the map lists only the project's own rules.
- A host name with no chart beside it takes the chart's room. One too long for its row loses its middle labels:
  its first label and its domain stay, so regional mirrors read apart; hover shows it whole.
- The map draws up to 18 hosts. Hosts that wait for approval and blocked hosts are drawn before
  the others, and **and N more** under the map opens a list of the hosts it left out.
- Press a blocked host on the map, or a Blocked row in Connections, to open why it was blocked and
  its rule; press a host marked Needs approval to open the approval. Hover an allowed host to see
  the rule that allows it. A row on Blocked activity opens the same panel beside the
  list, which keeps its filter and the sidebar's selection.

On the throughput chart, each blocked attempt is a dotted red line at the moment it happened.
Point at one to see the host, the box that asked and the reason. Attempts a few pixels apart
share one line and one popup. Where samples are missing the line breaks; it is not drawn
straight across the gap.

In the Connections list, the size of each connection sits in front of a faint graph: the rate
between that box and that host in the 30 seconds before the connection.

## Landing work on the Review page

The Review page follows work from a fork to the remote:

1. **Forks.** The list sorts forks by the state each row shows: ready to merge, changes
   requested or to review, checks failed, merge conflict, changed after review, failed and
   cleanup needed come before running and waiting forks. A fork opens on **Summary**, with its tasks, screenshots,
   artifacts and the Agent notes. Under any notice, the Summary starts with **What changes for your users**
   and **How to try it**: the lines the agent starts with those labels in its task log, as coop's loop
   asks. A fork without them offers **Ask the agent**, which asks in the fork's
   conversation. While the agent writes, the notice says so and the button waits; its answer's two
   lines then take the notice's place, as plain text, until the window closes (the task log's lines
   win). An answer without them keeps the notice, which says so. Select **Commits** to see the fork’s history. Click a
   commit to inspect its own diff. Back returns to the list.
   - **Files changed**: the diff. A file's **Open** button opens it at its first changed line.
     Its header stays at the top while you scroll through the file. Use the
     expand icon beside the viewed count to hide or restore the review list.
     Click the count to list every changed file with its viewed mark and size; type to
     filter it, and choose a file to go to it. The right arrow beside the count, or cmd-shift-u,
     advances to the next unviewed file, then the next outstanding comment; the left arrow goes
     back to the previous one, round the ends. Both stay, disabled, once every file is viewed.
     Mark files **Viewed** and send the review separately.
     The wrap button beside **Auto review** wraps long lines onto more rows, so every
     character can be read; the window remembers the choice. With wrap off, a sideways scroll
     over a file moves its code while the line numbers and the file's header stay, and a
     scrollbar at the file's bottom edge shows when one of its lines is wider than the pane.
     The button beside it folds every file, and opens them all again, as on Uncommitted changes.
     The **Review** menu says on its own line what the review will send, the typed note included.
     When the fork has edits, switch between **Committed** and **Uncommitted**.
     **Review them** opens the fork’s uncommitted files. Stage files or
     hunks and commit directly to the fork. The review refreshes after the commit.
     **Uncommitted changes** in the fork header opens the same files. It
     disappears when the fork is clean.
   - **Checks**: what the fork goes through before it lands (below).
   - **Conversation** shows the fork’s discussion. **Loop output** shows its log.

   Everything about the fork's commits is what `coop fork review` prints. Git the window runs on
   a fork's folder reads none of the fork's own Git settings, which an agent can write to run
   code (see Git and the programs a repository names, below).
2. **Run checks** runs `coop fork review <name> --stat --gate --json`. It rebases a temporary copy onto
   your branch and runs the project's checks. When checks are due, **Run checks** is the
   main action. Once they pass, **Merge** takes its place. The arrow beside the main action
   opens the other options, including **Discard fork…**, which asks for confirmation.
   The header holds the page's one filled button: **Run checks** on the Checks tab and **Review**
   in Files changed are plain, and **Review** shows the count of comments not sent yet.
3. **Merge** asks first, then runs `coop fork merge <name> --yes`. coop rebases the commits, runs
   the checks, signs the commits if you sign commits, moves your branch forward and deletes the
   fork. `--yes` answers both of coop's questions, which is why the window asks its own.
   The branch opens next with the result: "Merged into main on this Mac. Push it so others and CI
   get it.", a filled **Push** (or **Sign and push**) and **Later**. A branch with no remote reads
   only that it is merged. The note stays until you push, press **Later** or open something else.
4. **Not pushed.** Select the branch to see commits its upstream lacks. The arrow at the end of
   a branch's row hides or shows its commits in the list. Every commit row, in the list and in
   the detail pane, reads the same way: its subject, then its id, its time, its signing and its size.
   Signing shows only for a person who signs commits: the list marks a commit still unsigned, the
   detail pane says Signed or Unsigned.
   To take back the latest local commit, choose **Undo last commit** in the branch's
   action menu (disabled, with the reason, while it cannot run), **Undo last commit** in that
   commit's header, or the undo button at the end of the branch's row in the list,
   which shows under the pointer or when Tab reaches the row. This moves the branch back one
   commit, like `git reset --soft HEAD^`. Your files and Git staging area stay
   intact, and the toast says the changes are in Uncommitted changes. Repeat to
   take back another commit.
   Merge commits and commits without a local parent need manual handling.
   **Sign** signs locally. Choose **Sign and push** from its menu to do both
   in one step. Once all commits are signed, the button changes to **Push**
   and its menu shows **Sign** disabled. All of this applies only when your
   global Git config sets `commit.gpgsign`, the setting coop itself follows; a
   repository's own config never turns it on. Otherwise the app shows no signing
   state, Needs you asks for no signature, and **Push** pushes the commits as they
   are. With a global `user.signingkey` but no `commit.gpgsign`, the menu still
   offers **Sign**.
   After the last push, the branch stays available in Review and shows
   **Nothing to push**. Select a shipped commit to inspect its diff.
   In **Worktrees**, **Pushed** means the tracked branch has the local
   commits. **Not merged into main** lists changes the default branch
   still lacks. To remove a worktree, open the branch action menu at
   the top right and choose **Remove worktree…**. Review what will be
   deleted before confirming. When the current worktree or fork tip
   has merged on GitHub, **Delete locally…** opens the same confirmation.
   The PR stays on GitHub. Removing a worktree keeps its Git branch.
   Signing includes unpushed merges and keeps their parents in order. Commits that
   descend from an unsigned commit also get new IDs and signatures. The button beside the
   "Not pushed" heading signs as needed and pushes each listed branch in turn.
   It stops at the first failure. A branch reads **N to push** (or **N unsigned**)
   in the list and its header alike. While a push runs, the branch it works on reads
   **Signing…** or **Pushing…** with a cyan pulse and the others it will reach read
   **Waiting to push**; the push buttons take the same word. Every fork state has one
   word and one color from one table: **Running** and **Merging** pulse cyan like a push.
5. **Shipped.** Select a project to see the destination branch in the heading, such as
   **Shipped to main**, when the commits share a known upstream. Overview counts distinct
   commits carrying a `Coop-Task` trailer for today and the preceding 13 local dates.
   If two selected checkouts share a commit, it contributes once.
   An opened commit shows its message body under the subject, folded after four lines, and its
   author and co-authors. The project appears in this line only in **All projects**. A subject that ends in `(#N)`, or reads
   `Merge pull request #N from …`, links pull request N when the project's origin is on GitHub.
   A commit a repository and one of its worktrees share is listed under the repository, and a
   commit only a worktree has carries the repository's name.
   **Undo this change…** in an opened commit's header, also in a done task's **Actions** menu, opens
   a card that says what undoing does. **Prepare the undo** adds a task named "Undo: <subject>" that
   names every commit of the change (all the commits of the task it closed) and starts it in a fork,
   as **Run in a fork** does. The agent adds commits that reverse the change; you review and merge them
   like any other work, and nothing changes until you merge. The window never reverts the change
   itself. For the newest commit that is not pushed, the card offers **Undo last commit** instead.
   The Super Agent can offer the same: its `undo <commit id>` offer opens that card. Rest the
   pointer on the offer to read the commit's subject.

### GitHub Actions in Review

With a GitHub.com origin and a signed-in GitHub CLI, Review shows workflow
results beside commits and published PRs. Rest the pointer on a status, or click it,
to see the jobs, with failures first. The card a rest opens stays while the pointer is
on the status or the card and closes shortly after it leaves both; a click keeps it
open. The jobs are read only after the pointer rests, and a card already loaded is
reused. Each row shows the workflow, job, trigger, result and
elapsed time when available. **View run** opens the job on GitHub. If GitHub
can’t list the jobs, the workflow link stays available. The Checks tab shows
local checks.

**Ask Super Agent** sends this snapshot to the project conversation. The agent
can also read recent results for the selected revision in its project context.
co:op includes up to 24 results with links and leaves out logs and step output.

While Review is active, co:op refreshes recent runs about every 45 seconds.
The list covers the latest 100 runs per visible repository. Selecting an older
commit can fetch its runs when co:op can verify that GitHub has the commit.
A missing icon means no result is available.

### Open a GitHub pull request

In **Review**, the worktree list shows matching GitHub pull requests
and their status automatically. Select a worktree to open its details.
The title links to GitHub. If you have local commits, sign and push them
first. A pushed branch with changes for the default branch offers
**Create pull request…** when there’s no matching PR. This uses the
existing branch and leaves uncommitted edits on your machine.

For a co:op fork, choose **Create pull request…** from the menu beside
the main action. In either preview, check the destination and edit the title.
It starts as the first task's title, with "and N more" when the fork has more tasks.
Write a summary or click the wand to draft one from task titles, completed
steps and commit subjects. The picker beside the wand starts with your
commit message model. Choosing a different model here saves it for PR
summaries only. While the summary is drafted, the field says **Writing a summary…**.
You can stop generation or edit the draft before sharing it. When a draft fails,
its notice offers **Try again**, which starts the same draft as the wand.

An open PR with new commits lists them under **Commits to push**, and its button
says **Pushing…** while they go. A merged PR says where it merged. A PR that cannot be
updated from here says why.

The summary appears first on GitHub. Each task shows its completed
steps, screenshots and commit links inline. Each comparison shows the original
and latest image side by side, with the changes outlined on both. With
numbered versions and no original, co:op compares the last two. Click a
screenshot in the desktop preview to enlarge it. Use the arrows to see the
other versions and the comparison. GitHub shows the originals below the comparison.
Tasks without images still appear. With no tasks, the description lists
the commits.

Use a GitHub.com origin with push access and sign in with `gh auth login`.
Your checkout and GitHub can have different commits on the target branch
as long as the PR contains the same commits and diff you reviewed.
If the PR would include other local commits, **Review branch** shows
what you haven't pushed.

If the fork, tasks or destination change, a notice says the preview is out of date;
click **Reload preview** beside it.
co:op keeps your edited title, manually edited summary and screenshot choice.
Generate a fresh summary if you used the draft without editing it.
Review the preview before you click **Create pull request**.

co:op pushes the reviewed commit to a new `coop/…` branch. **Include screenshots**
[attaches images to the PR description](https://docs.github.com/en/github-cli/github-cli/attaching-files-with-github-cli)
under each task. Git LFS is only needed if the fork commits LFS files.
Turn off **Include screenshots** for a text-only PR.

If your GitHub CLI lacks `--attach`, you have more than 50 images or an
image exceeds 10 MB, the preview shows a separate `coop-images/…` branch
for the pictures. Both methods keep screenshots out of the code diff.
If creation is interrupted, retry to find the existing pull request.
If some uploads failed, open the PR on GitHub to check the images.

After publishing, you return to the fork in Review. The header shows the
local fork on the left. Click the PR title or number on the right to open
it on GitHub. The icons beside the link show PR status and GitHub Actions.
The repository and base branch appear below. Hover there to see the source
branch too. The Actions result follows the remote commit even when
your fork has newer changes. The actions menu offers **Merge on this Mac…**.
Discarding the local fork leaves the PR and its branch on GitHub.

If you closed a PR without merging it, choose **Reopen PR…** in the fork header.
Check the branches, summary, completed tasks and screenshots, then click
**Reopen PR #42**. If the source branch was deleted, co:op recreates it at
the PR's last published commit. It leaves a branch that moved to a different
commit untouched. Once the PR is open, co:op refreshes the description from the current fork.
The PR keeps its title, discussion and any text around co:op's task list.
Edit the summary or click the wand to draft a new one.
If someone edits the description on GitHub, reload the preview to see
their changes before publishing. Merged PRs can only be viewed.

If you added commits to the fork, check the list in the preview.
**Reopen and push 2 commits**, for example, reopens the same PR and
pushes those two commits. For an open PR, choose **Push commits…** to
review the list first. co:op checks that the PR branch still points to
the saved commit and that your changes extend it.

co:op remembers PRs you create on this Mac. The saved link appears while
co:op reads the fork and checks GitHub. Returning to the same fork within
30 seconds can reuse the result if the commit is unchanged.
co:op checks GitHub about every 30 seconds and when you return to the
window after a few seconds away. When the PR branch is ahead,
**Get the latest 2 commits** becomes the primary action and shows the incoming count.
Save or discard any fork edits first.

Get the latest updates only the idle fork. Review the new commits before merging.
co:op can fast-forward a linear history. Diverged branches, merge commits,
submodule updates and Git LFS changes need manual handling.

### Review changes in your checkout

In **Review**, **Uncommitted changes** counts changed and untracked files
in the checkout you're reviewing. Its arrow offers **Discarded changes**
and **Open in editor** for that checkout. When there are no changes,
the button is disabled and the arrow still opens the menu.

If tracked changes in the parent project block a merge, **Checks** shows
how many files are blocking it. Open **Uncommitted changes** there to
review the parent checkout. The list and diff follow edits and staging
automatically.

Review and Uncommitted changes load all files in one scrolling diff.
co:op marks oversized previews and continues with the next file. Click a
filename in the sidebar to jump to its changes. This unfolds the file if
needed and keeps the other matching files in view. Click a file header
to fold it. Jumping between files leaves your selection intact.

In **Uncommitted changes**, use the arrows to move between matching
files or press ⇧⌘U to go forward. The toolbar lets you wrap long lines
and collapse or expand all files. Only committed diffs track **Viewed**.

In **Uncommitted changes**, a modified picture appears beside its version from the last
commit. An SVG also shows its text diff. Open a commit from a branch or a fork, or look
under **Files changed** in a fork, to see the pictures from that change. Click either
picture to compare both versions in the viewer. A new or deleted picture has just one version.

For a Markdown file up to 512 KiB, turn on **Rendered** in the file header to read the
working copy as a page. Turn it off to comment on lines or stage part of the file.

In the project checkout, click a line to comment. Drag or Shift-click
to select a range in one hunk. Press Return or **Add comment** to keep
the comment under the selected lines. Click it to edit it. The arrows
by the comment count jump between comments in file order.

If a file has changed, the comment arrows still reach its original
excerpt under **Earlier diff**. Open **Review** to add a final note.
**Send to Super Agent** sends one message to the project conversation.
Closing the menu keeps the draft. In both kinds of review, **Discard**
asks how many unsent comments, and whether the final note, it will delete,
then **Delete** clears them for that review and says how many went.
Commit messages and chat drafts stay intact.

Command-click or Control-click filenames to highlight individual files.
Shift-click highlights a range of visible files. Right-click a highlighted file
to stage or discard the group. Right-click any other file to act on that file
alone. The **More** button at a file row's end, shown under the pointer or when Tab reaches it,
opens the same menu from the keyboard. Discard asks you to confirm the files in the menu.

Only checked files and hunks go into a commit. Use **Stage file** or its
checkbox to stage the entire file. In a modified text file, click
**Stage** on a hunk's header row, the "Line N" row above its code, to include that block in the
co:op commit. A cyan gutter and line numbers mark the selected edits. Red
and green still distinguish removals and additions. Click **Staged** to
leave the hunk out again. Hover to see the Git range. Changing this selection
leaves your Git index untouched.
The arrows jump between hunks. A dash
in a file checkbox indicates a hunk selection. You can combine files and hunks
in the same commit. New, deleted, binary and truncated files need whole-file
selection. If staged and working edits overlap, select both hunks together.

Enter a message or click the wand to draft one from your selection.
While the draft is being written, the field says **Writing a message…** and
Commit says it waits for the draft; click the square Stop button in the
same spot to cancel. You can start a new draft immediately. Hover
over the provider icon beside the wand to see the current model. Click it
to search signed-in providers and their models. co:op
remembers this choice across projects and restarts. Chat, task and review
model choices stay separate. If the saved provider signs out, sign in again
or choose another provider.

co:op sends only the selected diff, without surrounding lines. You can edit
the draft before clicking **Commit**. Offline projects, protected files,
suspected credentials and diffs over 64 KiB require a manual message or a
smaller selection.

**Commit** includes the full working copy of each checked file and just the
chosen blocks of partially checked files. Other staging stays intact. A changed
file loses its check on an external edit. Changing the branch, HEAD or Git
staging outside co:op clears the selection.

co:op signs each new commit with your host Git key. If signing fails, the
branch and index stay unchanged. Check your Git identity and signing key,
then retry. Once the checkout is clean, **Back to Review** counts down
from five seconds. Click it to return immediately or **Stay** to keep
watching for changes.

Click **Discard** beside a hunk to remove just that block immediately.
co:op keeps the other staged hunks checked when it can verify their edits.

To discard entire files, right-click them in the sidebar, or use a row's **More** button, and confirm.
The question names one file, or counts several; Cancel has the keyboard, and choosing other files closes it.
The files disappear immediately while Git restores the version in HEAD
or removes a new file. If Git refuses the discard, co:op shows the files
again and explains what happened.

Open **Discarded changes** at the bottom of Changed files. If the checkout is
clean, you can also open it from Review. Expand a discard to see the lines
that changed. For a group, expand a filename to inspect its diff. You can
inspect saved changes even when Restore is unavailable. Some older hunks
lack the original lines. co:op says when it cannot reconstruct them.

Choose **Restore** beside the file, group or hunk you want. Files discarded
together come back together, including their Git staging. Other files keep
their edits.

If a file or its staging has changed, the row explains why Restore is
unavailable. For successive hunks in one file, you may need to restore the
newer hunk first. The folder icon shows the saved data in Finder.

co:op keeps completed discards outside the checkout for seven days, including
across restarts. Whole-file discards save the original files and their staged
patch. Text hunks save the selected patch and the edits needed to reverse it.
Interrupted operations keep their recovery files.

Wait for any running loop to finish before changing files. Use the back
arrow or **Review** in the header to return to Checks and choose **Merge again**.

The search above the list narrows all four sections. It finds a fork by its name, project or
branch, a worktree by its name, branch or repository, an unpushed branch by its name or project,
and a commit by its subject, task, project, repository or the start of its sha. A branch found only
by some of its commits lists just those, and Not pushed then counts them out of all its commits:
**Push all** still pushes every branch. The search covers the commits read so far; **Search older
commits** at the end of the list reads the next 60. A search that finds nothing shows "No fork,
branch or commit matches" with the typed text, a **Clear search** button and, when older commits
exist, **Search older commits**. When the search leaves the open fork, branch or commit out of the
list, a line over the detail says so.

A fork's meter counts reviewed tasks as done. Tasks currently under review and
blocked tasks are included in the total. Discard returns assignments to Todo,
including those that passed review. Blocked tasks stay blocked. Stop controls
the fork's background loop. A conversation can keep a box active on its own.

A task that must run outside a box appears in Needs you with its handoff reason. It and
tasks that depend on it wait in the timeline until that handoff clears.

**Sign**, **Push** and **Sign and push** show progress on the button. If a
command fails, co:op opens its output in the bottom terminal. For a failed push,
the affected branch shows the reason when known. **Show the log** reopens the output without
retrying the push. When the remote refused the push because it has new commits, the main button
becomes **Update from the remote** for that project: it fetches and rebases the branch onto the
remote, as the Shipped section's button does, and undoes an update that stops on a conflict.
**Push** waits in the menu beside it until the update succeeds. co:op logs these commands to `~/.cache/coop-gui/run` so they can finish
if the window closes.

A change's size is shown as lines added and removed and five squares: green for the share that
was added, red for the share removed. A side that changed anything keeps one square.

A button that cannot be pressed says why when the pointer rests on it.

### The Checks tab

The tab lists what a fork goes through before it lands, and how each stands:

| Check | Where it comes from |
| --- | --- |
| Fits on the latest <branch> | The last **Run checks** or merge from this window, else the fork's last check run |
| Each project check | The same run, one line per check with its name, command and result. Before any run, the fork's `last_checks` from `coop status --json`, else the project's `checks.list` |
| Changes that need your review | What `coop fork review` flags in the change |
| Unsaved edits in this fork | `coop fork ls` |

A `gate:` that names its checks (`lint: make lint`) gets one line per name. A one-command `gate:`
gets one line, "Project checks". A project with no `gate:` shows that line as a caution with
**Ask for checks**, which adds a self-contained task to the project's queue once.

When the fork's commits conflict with the branch, the first step's output lists the files they
conflict in, from `checks.conflict_files` of the review or of the fork's last check run.

Click **Fits on the latest <branch>** or a check to read that step's output. **Run checks** runs
`coop fork review <name> --stat --gate --json`: each check's result and time come from its
`checks.list`, and its output from what coop prints on stderr as it runs. A merge has no JSON
form, so its output is split at the lines coop prints for each check ("Running <name>: …" or
"Running: …", then "✓ <name> passed in …" or "✗ <name> failed in …"). The fork's last check run,
from a review or a merge outside this window, has results but no output.

A run is kept while the window is open and its fork exists. Of each step's output the tab shows
the newest 1,000 to 2,000 lines, under a line that counts the earlier ones; the whole output is
in its file in `~/.cache/coop-gui/run`. When the fork gets a newer commit, the tab says
the run is out of date. A fork whose last run failed reads "Checks failed" in the list until then,
and its Summary opens with the failed check, its time and exit code, and **Go to checks**. A run
with no kept output shows one line under the steps, and its failed step is picked. A fork coop
lists as in conflict shows its rebase step failed, and earlier results as out of date. A merge
refused for the project folder's uncommitted edits keeps its steps, not run, under a notice that
names the changed files; **Merge again** stays off until none are left.

**Fix with the agent** sits on a failed check's row, in the Summary's notice, and is the fork's
main button while its checks have failed (Run checks and Restart loop move to the arrow's menu).
It sends the check's name, how it failed and the last 40 lines of its output to the fork's loop
through `coop fork rework`, the path Request changes takes, and the Loop output tab shows the work.
A fork whose loop stopped says coop's reason, and the cause coop printed under "Last attempt:" at
the end of the loop's output; **Ask why** sends those lines to the fork's agent in the
Conversation tab and opens it. Both are off, with the reason on hover, while the fork's agent works.

### Branches

On a project's branch page, the branch name opens the branch menu. It lists the repository's
local branches with the current one ticked. A row switches to its branch (`git switch`), the
field under the list creates a branch at the current commit and switches to it
(`git switch -c`), and the bin on a row deletes that branch (`git branch -d`, never forced). A
fork and a linked worktree have no branch menu.

- A switch and a new branch wait while a loop or an agent works in the project, and every
  branch command waits for a push, a sign or an update that is running.
- Git refuses a switch that would overwrite your uncommitted changes. The app says which file.
- A branch with commits on no other local branch asks first. Git still deletes it only when
  those commits are on its remote or merged into the current branch.
- The app refuses a branch command while a merge, rebase, cherry-pick, revert or bisect is not
  finished, for a branch another worktree has checked out or is rebasing, and for a name that
  differs from another branch only in letter case or accents. Use a terminal for those.
- A typed name is checked before Git sees it: no spaces, no leading `-`, none of `~^:?*[\`.
- A deleted branch's `branch.<name>.*` settings stay in the repository's config, so a later
  branch of the same name follows the same remote branch.

## Comments for an agent

Each hunk starts with a row that names the lines it covers, such as **Lines 38–64**, and the
function Git found for it; Git's own `@@` header is on hover. Fork and commit diffs, Uncommitted
changes, Discarded changes and setup's previews draw it the same way, and comments and the comment
field look and sit the same under the code on every diff.
A renamed file's header shows its old path, muted, then an arrow and the new path. A path Git
prints in quotes, for a name with a quote, a tab or a letter outside ASCII, shows as its real name,
and Viewed, the file list and the editor button use that name; a tab or other control character in
a name shows as its symbol, such as ␉, so the name stays on one line. In Uncommitted changes a
name with a control character or bytes that are not UTF-8 shows the same way, as its own read-only
row that cannot be staged, discarded or opened. A change to a
file's mode is a row in words, **Made executable** or **No longer executable**, with the modes on
hover, above any hunk of the same file. A last line with no newline has a row under it, **No newline
at the end of the file**, with that line's sign. In **Uncommitted changes**, a staged rename takes one row.
Its checkbox and **Discard** act on both paths. Use the row’s menu to stage just the new file
or just the removal. The paths pair only when the same nonempty contents are staged for
deletion at one path and added at exactly one other path.

Click a line in a fork or commit diff to comment on it. A comment stays under its line,
and nothing is sent until you press the button above the diff. All the comments on one commit or
one fork go together.

- **On a commit that is on the branch**, **Send as a task** runs `coop tasks add` in that project.
  The task names the commit and the task it closed, and quotes each comment with its file, line
  and the line's text, because the agent that takes the task has not seen this window. The line
  above the diff then names the new task and opens it on the Tasks page.
- **Request changes** sends the review through the fork's conversation. Sending a message
  there also includes unsent comments. A running loop or busy agent leaves the draft in place.
- **Auto review** asks the selected agent for suggestions. Choose which findings to include
  before sending them to the fork. While it runs the button says **Reviewing…** and its card
  holds **Stop review**. Afterwards it says **2 findings** (a press goes to the first
  finding; its arrow starts another) or **Nothing found**. The button keeps one short width in
  every state, so the bar stays on one row at the smallest window. A review that failed
  shows the reason under the bar with **Review again**. Replies and follow-up questions appear under the comment.
- **Copy** puts the comments on the clipboard as text, for any other agent.

A normal launch keeps fork review threads and message drafts in `drafts.json` beside
the GUI state file. Comments on a landed commit stay in the current window.

Each agent conversation is saved in `~/.local/state/coop-gui/threads` as it changes, so it
reopens after a restart. The file keeps every message. Of what the steps ran and returned, it
keeps the newest 1 MB, so after a restart an older step shows its title alone.

## What it changes

- **Send answer** uses `coop tasks unblock` in that project. The app sends the active
  question number when available and passes the answer as a single argument.
- **Create pull request** uses the GitHub CLI account for both the HTTPS push and the
  GitHub API. The push runs in a private Git directory with the destination and authentication
  helper set explicitly. The fork's own Git configuration stays out of that directory.
- **Merge**, **Sign** and **Sign and push**, on the Review page, as described above. A push runs
  with `GIT_TERMINAL_PROMPT=0`, so Git fails and says why where it would have asked for a
  password. **Push** in the push menu runs the same push as the button. A push that failed for a
  password or a passphrase offers **Push in a terminal** beside its reason, where you can type it.
  For a branch not on the remote yet, **Push** publishes it: `git push <remote> refs/heads/<branch>:refs/heads/<branch>`,
  never forced, to the repository's only remote, or `origin` among several, whose every push address
  must be https, ssh or git. Once that push succeeds, co:op writes the branch's `branch.<branch>.remote`
  and `branch.<branch>.merge` into a copy of the repository's config and renames the copy into place
  under Git's lock, only if the config did not change meanwhile and is a plain file, not a link; if
  that fails, the push stands and the notice says co:op could not set the branch to follow its remote.
  A linked worktree's branch follows its remote the same way, through its repository's config. In a
  submodule co:op pushes the branch but does not write the config; the notice says so and offers
  **Copy the command**, which copies `git push -u <remote> refs/heads/<branch>:refs/heads/<branch>`
  for a terminal. With no remote, or several and none named origin, Push is disabled and says why.
- **Check the remote** and **Get the latest**, in the push menu, run `git fetch` and `git pull --ff-only`.
  Get the latest only moves the branch forward: it never merges or rebases. Like **Update from the
  remote**, neither asks
  for a password or a passphrase: no terminal, no password program, and ssh in batch mode, so Git
  fails instead. Your own ssh command (`GIT_SSH_COMMAND`, or `core.sshCommand` in your global Git
  config) and your credential helper still run; one set in the repository's own config does not
  (see below). A transfer that stalls gives up, and any run is stopped after five
  minutes. A failure reads as one line with Git's reason, and the toast's copy button adds the
  last 64 KB that Git printed. If **Update from the remote** stops on a rebase conflict,
  the update is undone and the checkout is left as it was. The branch's row on Review then lists
  the files Git said conflict, and **Resolve with agent** opens the project's Super Agent conversation with a fixed
  request: rebase the branch onto its remote, resolve the conflicts, run the checks, report each
  file, and push nothing. The request holds the two branch names and no file name. While the agent
  works the row reads "Update waits on the agent". Its commits show on the branch for your review.
  If you sign commits, co:op signs them after the run. The next successful update removes the note.

  If the update succeeds but your uncommitted changes conflict with it, the update stays.
  Git keeps a copy of your changes. **Resolve with agent** asks the agent to combine both
  versions, run the checks and leave the changes uncommitted.
- **Reopen**, offered by a project's agent, runs `coop tasks reopen` with your feedback. When more
  than two commits carry the task's `Coop-Task` trailer, or co:op [can't keep the pair](../docs/loop.md#reopen-a-finished-task),
  co:op refuses with exit code 3, and the offer shows why with **Create follow-up task** and
  **Cancel**. Create runs `coop tasks add` in the
  task's queue: the new task names the finished one, keeps the feedback whole and copies its
  acceptance criteria. The finished task stays as it is. On the Review page the same refusal turns
  the comments into a new task, to send with one more press.

### Git and the programs a repository names

A box can write its project's `.git`, and Git runs the programs a repository's config names:
hooks, a file monitor, filter and diff drivers, an ssh command, a credential helper, a password
program. So every Git command the window runs on a project, a fork or a worktree, the background
history readers included, runs without the repository's own config and hooks (`gui/src/git.rs`).
Git sees a coop-owned copy of the repository's settings that keeps only data (remotes, branch
tracking, your name and email, layout), as coop's own commands do. Your system and global Git
config still apply, including an `includeIf "gitdir:…"` for the project's folder, so your
identity, signing, credential helper and ssh setup work as in a terminal. A credential, http or
ssh setting in the repository's own config is not used; when a Fetch, Pull or Push fails, the
message names it, so you can move it to your global config. Hooks never run, your global ones
and Git LFS's pre-push hook included, so a Push of a repository that uses Git LFS runs
`git lfs push` first, and is refused when git-lfs is not installed. Fetch, Pull and Push reach a
remote only over https, ssh or git: a remote that is a folder on this Mac runs that repository's
hooks, so use a terminal for one. A repository that borrows objects from another
(`objects/info/alternates`) is not fetched or pushed from the window. These commands leave no
reflog lines; `ORIG_HEAD` and `FETCH_HEAD` are kept. Git never enters a
submodule, and the readers never reach a remote, so a partial clone's commit shows no diff for a
file that is not on this Mac. A repository whose `.git` file or link points at a git folder that
does not name it back is not read, nor is one whose object or ref store links elsewhere.
- **Send as a task**, above a commit's diff, runs `coop tasks add` in that project. Each comment
  is passed as an argument. **Request changes** sends the comments to the fork's agent
  in the conversation shared between Tasks and Review.
- **Sign in**, on a Needs-you item, on a signed-out account's card and on its Overview line, opens the same sign-in tab
  as setup: `coop login <agent>@<account>` runs in the panel below, where its questions and its
  code can be read. A sign-in that worked closes its tab and says so; one that failed keeps the
  tab open with what it printed. On simulated data the tab opens with no command behind it. No
  Needs-you item opens a terminal outside the app: an item that names no task or fork opens the
  page that lists them. An item shows no command; its button says what it does when the pointer
  rests on it.
- On **Boxes**, **Start dev server** runs `coop up --serve` in the selected project when it
  declares `serve.command`. It starts or reuses automatic dependencies before launching the app.
  Projects without a dev server can use **Start services** to run `coop up` for Compose or
  automatic dependencies. Both first read the start's review, `coop up --json` or
  `coop up --serve --json`: a panel beside the page shows the volumes, secret files and service
  images it would use and asks **Approve** or **Decline**. A dev server's review also shows its
  command exactly as coop wrote it, whether it runs again on changes, the project's network mode
  and whether coop starts the services. When a `uses:` dependency has run since before its approval
  changed, the panel names it and asks whether to restart it. Under **Also starts** it lists each
  approved `uses:` dependency the start starts first (coop's `start_uses`): its name, its folder
  (in full on hover) and its ports, as plain text; nothing is asked about them and the start's
  arguments stay the same. While coop downloads a service image to read the review, the panel
  opens and says `Downloading <image> to read what it needs…` from coop's stderr line. The Boxes table stays left of the panel at any window size and scrolls sideways
  when its columns do not fit; the summary tiles stand two by two. The approved start runs as
  `coop up [--serve] --digest <digest> --yes`, with `--allow-secret-files` and `--restart-uses`
  only for a yes to those questions, in the bottom terminal, which shows its output and asks
  nothing; a start with nothing to approve goes straight there. When coop refuses that start,
  such as for a review that changed, the panel says so in its own words and **Review again** reads
  a fresh review; coop's words stay in the terminal, which also carries the dev server's output,
  so the panel shows none of its lines. The bottom terminal updates build progress in place and keeps
  the final steps, startup output and prompts in scrollback. Collapse the
  terminal to keep the dev server running. Closing its tab stops the foreground command.
  Quitting the desktop app also stops dev servers and Compose services it started,
  including automatic dependencies. co:op keeps volumes, services it reused and servers
  still needed by another running co:op box or an approved consumer's Compose stack.
  A `coop up` launched from your own terminal keeps its usual lifetime.
- **Overview** with one project chosen offers the same start as **Start preview** in its title row,
  and Boxes and Overview read one state. With the review beside it at a small window, Overview's
  tiles stand two by two and its panels one under another. While it starts the button is busy; then **Open preview**
  opens the address the container runtime reports for the dev server's box (its arrow lists every
  address when there are several) and **Stop preview** stops it on a second press within six
  seconds: a preview this window started stops as closing its console tab does, one started
  elsewhere with `coop stop <id>`. On Boxes, Stop on a dev server's row, a fork's included, runs
  `coop stop <id>` for that box and leaves the fork's loop running; Stop on a detached fork's agent
  row stops its loop with `coop fork stop <name>`. A start that failed shows a notice with its last lines and
  **Show the log**. A project with no `serve.command` shows no preview control in its title row; a new
  one is offered **Set up project**, which files a task for its agent, on its Setup page once its
  sandbox is ready and on its empty Tasks board. With All projects chosen, Overview lists each project whose preview runs, with **Open**.
  While the checkout's network access waits for approval (the request Needs you offers to review),
  Start preview reads no start review: it opens that access review on the Network page, the fork's
  own for a fork, and keeps the start. After **Approve** the window goes back to the page Start was
  pressed on and reads the start's review, which starts at once or asks what it still needs. Decline
  or closing the panel starts nothing. A project whose access is approved starts as before.
  A start the console ran that fails before its preview served, or a review coop refused, while the
  access waits opens the same approval, once per press; Stop preview, or a server that came up and
  ends later, opens nothing. When the one start that went on from an Approve is refused for its
  access all the same, its panel shows co:op's reason and **Review again**, which checks again.
- **Review** offers the same control in a fork's header, left of **Merge**: the review reads
  `coop up --serve` in the fork's folder and asks its own questions, and the preview runs in the bottom
  bar's background work as `Preview · <project> · fork <name>`. While the fork's preview runs, **Merge** says to stop it
  first, because `coop fork merge` refuses while a fork's box runs; **Discard** stops it first. When
  the Super Agent offers `preview <fork>`, the button opens that review only for a fork of the
  conversation's project with exactly that name; any other name draws no button.
- Each dev server shows its own published ports. Click an HTTP address to open it or a WebSocket
  address to copy it. Boxes names each server after its project and marks dependencies.
  Click the terminal icon beside a server or its **Dev server** entry in the sidebar to follow
  the main container's logs in the bottom terminal. Use **Stop** on a dev server to stop that run.
  **Stop services** runs `coop down` for persistent services and keeps their volumes.
- **Boxes** shows which projects depend on a server and when an idle Super Agent is due
  to stop. **Ready** means a passing runtime health check or, for a dev server without one,
  that all its verified local TCP ports accepted connections. Hover the mark at the start of its row
  to tell which. With no reliable readiness signal it says **Running**.
- **Background work** sits at the right end of the window's bottom bar. Work the app starts by
  itself or that asks nothing (box builds, a start of services or a preview after its review, a
  first loop's build, setup's builds and its Fetch the full history, a push, sign, merge or checks)
  runs without opening a tab. The control reads **N running** with a spinner while work runs and
  **N failed** in red for a failure not yet seen; pressing it lists what runs (what, project, for
  how long) and what ended in the last hour, the last 20 (result, how long it took, how long ago). Pressing a row opens its output in a
  console tab, live while it runs. A failure also shows a toast with **Show output**. A command that
  asks something (a sign-in, `git push` at a terminal, a fix coop named) still opens its tab.
  Closing a command's tab keeps it in the list, and one that still runs goes on. **Stop** in its output
  ends it on the second press. Closing the tab of a running sign-in cancels the sign-in.
- **Boxes → Diagnostics** and **Help → Diagnostics** show the latest 160 events on this
  device across all projects. Search by project, event or result. Select **Failures** or
  **Warnings** to narrow the list. Open **Startup steps** and click **Duration** to
  find the slowest step. Click a repeat count to see individual memory readings.
  Click an event whose output co:op still keeps in this session (a command's terminal, a
  branch action's log or an agent's startup steps) to open that output in a console tab.
  A row with nothing more than the table shows opens nothing. Hover the time for the exact
  time, and hover a row to copy the event. A failure message the app shows is listed under
  what you were doing, such as **Create task**, or as **App message** where the app cannot
  tell. Its message shows in Diagnostics until the app quits and is not written to the history,
  which keeps **Failed** or **Warning**; a window on simulated data keeps its events in memory only. You can review paused messages and reopen quiet
  terminals above the list, even with filters active. History records project names,
  operation labels, timing and outcomes. It excludes prompts, arguments, command
  output and credentials.
  **Show Logs in Finder** reveals the local diagnostics file or its folder. **Copy Debug
  Info** includes the app build, CLI version, update settings and runtime. **Report an Issue**
  opens GitHub without attaching or sending anything.
- **Needs you** groups related blockers by project. A group's row names how many of what
  ("2 questions from …"), its oldest time and its first item's button; click the row to see
  the affected tasks and the items under it. The Overview's Needs you panel shows the first
  five rows of the same list, in the same order: what stops running work first, then the
  longest wait. It lists required box builds and opens approvals on **Network**. When nothing
  waits, Overview draws no Needs you panel and the Running panel takes the row.
  Only the first row's button is filled, here and in the Overview's list; the others are plain.
  With one project chosen in the sidebar, a row's second line leaves that project's name out.
  Opening a project starts a missing Docker image rebuild in the background when
  the exact inputs are already approved. **Build** starts that same rebuild by hand.
  For new or changed inputs, choose **Review changes** in the conversation or Needs you.
  The panel shows changes since the last successful build, or the full saved files
  when there is no earlier copy. **Show files** opens the saved folder in Finder.
  Press ⇧⌘. to see hidden files there. Large or binary files need this step.
  **Approve & build** runs those files with open network access. A review expires
  after ten minutes. If the inputs change, review the new copy before building.
  **Show the build** and the **Box build** tab show progress in the bottom terminal.
- **Stop**, on a running fork, runs `coop fork stop <name>`. The fork's work and its task stay.
  While the loop runs it is the header's main button, and **Stop loop** sits in the arrow menu.
- The arrow menu beside a fork's main button lists every fork action: **Run checks**,
  **Create pull request…**, **Open in editor**, **Stop loop** or **Restart loop**, then **Discard
  fork…**. One that cannot run now is dimmed and says why on hover. The fork, branch, worktree and
  commit headers keep the main button on the title's row, at one height, with one place left of it
  for a second, plain button. The list button beside the page title looks pressed in while the
  list is hidden.
- **Open in editor**, on a fork, runs `coop fork open <name>`. **Open**, on a file in a diff,
  starts your editor on that file at its first changed line. The editor is chosen the way coop
  chooses one: `COOP_EDITOR` (the environment or coop.conf), then your global Git `core.editor`,
  then the first of cursor, code, zed, idea and subl that is installed, then `$VISUAL` or
  `$EDITOR`. With none of those, the file opens in the app macOS uses for text. VS Code and its
  relatives, Zed, Sublime Text, the JetBrains editors, TextMate and the usual terminal editors
  each get the line the way they read one; any other command gets the file alone. A terminal
  editor opens in a terminal. A commit's file opens from the project's folder and a fork's from
  the fork's folder. An isolated fork's files have no **Open** button, because coop gives such a
  fork's editor a private copy: use **Open in editor**.
- On simulated data none of these touch the machine. Checks, merges, signing and pushing play a
  scripted output and change only the simulated world. Two simulated forks start with a check
  run already made, one that passed and one that failed. A simulated fork's agent answers a request for
  changes by itself about 14 seconds later, with one new commit.

When it runs from the app bundle on this Mac's data, a new item in Needs you raises a macOS
notification. Items already waiting when the window opens do not.

## Limits and behavior

- Usage refreshes about every five minutes and after a sign-in change. Project status and
  network watches update independently.
- Live tokens and cost appear when co:op reports them. An execution can identify its task
  directly. For a network record without an execution, a single claimed task gives the
  window a fallback.
- The window reads container figures from Apple Container or Docker. Session totals include the helpers that
  belong to that session. The network filter sees traffic twice, so the totals skip its
  copy of the traffic.
- Boxes and Network open with the same row of stat tiles as Overview and Accounts. On Boxes the CPU
  and Memory captions split each figure between your containers and coop's helpers. On Network the
  Blocked tries and Blocked sites tiles open Blocked activity.
- On Boxes, a container's first published port is a link that opens in the browser. With more
  ports, **+N** beside it opens a menu of every port as a link.
- **Past runs** lists all available runs in the selected scope, newest first.
  Scroll, drag the scrollbar or use the arrows to move five runs at a time.
  Select a row to open its network details. Runs with only an SSH log
  show sign-ins and refusals.
- **Connections** lists every recorded connection for the sessions shown.
  Use the arrows to move one screen at a time or scroll to any row. The
  range in the header follows the visible connections.
- Check output stays in the window. co:op retains the result and duration of the last run.
- **Discard** asks for confirmation before removing a fork and its work. **Merge** runs
  the project's merge policy. Once a merge or check starts, the window cannot cancel it.

## Editing and reading

Use the arrow keys to move through a field, Shift to extend a selection, Option with
Left or Right to move by word, and Command with Left or Right to reach a line boundary.
In message fields, Return sends and Shift-Return inserts a line. While an agent answers, Return
or the clock button queues the message above the message box, and the square button stops the
agent. Each queued message goes to its own conversation after the answer before it, one at a time,
whatever page is open. Press a queued message to load its text and files into the message box.
You can paste a screenshot or drop a file. Return or the checkmark saves the message in place.
Escape or **Cancel** keeps the original. Either way your earlier draft comes back. Press × to
remove a queued message. The arrow on a queued message sends it now: the agent is asked to stop
its answer, as Stop asks, and once it has, that message goes next, the stopped answer is marked
interrupted, and the others follow in order. With two or more waiting, **Send all now** sends them
together as one message, in order and separated by a rule, with every file each names; messages
that attach different files under one name go one at a time. Nothing else goes out while the
answer stops, and Stop still stops the agent and keeps every message. After Stop, a failed answer, an
agent that ended or a file that is gone, the queue waits until you press **Send next**, and Return
adds behind it. The regular window restores queued messages paused. After an interruption,
co:op checks delivery records and refreshes the running container list. An already
dispatched message stays out of the retry queue. Windows launched with explicit flags
use separate project transcripts and leave the regular window's drafts alone. A file named in a sent message is a tag
with a picture or page sign. Rest the pointer on it to see its type and folder, with a thumbnail
for a picture in a project or fork folder; click it to open a picture in the viewer, a page in the
browser and any other project file in the editor. In the viewer, Escape closes one layer at a time:
a comment's box (it asks first when you wrote in it, also with the cursor still in its field; Cancel puts the cursor back there), drawing, the Compare with choice, the comparison,
the zoom, and the viewer last. A tag whose file is gone is struck through and
says so when clicked. Select text in messages and logs to copy it. A drag that selects text over a link leaves the link closed.
A click on a file link opens the file the name leads to once every symbolic link is followed, and that file's own name chooses how it opens: a link named `report.html` that leads to `run.command` opens in the editor as text. A page (`.html` or `.htm`) opens in the app that opens `https` addresses on this Mac, which is your default browser, whatever app macOS would choose for the file itself. When macOS names no such app, the page is not opened and a notice says so. A file that is gone, a folder, and a link that leads out of the project open nothing. When a file link's text shows a file name or a path and the link opens another file, the real file follows the text in parentheses, as in `README.md (.envrc)` or `.github/workflows/ci.yml (tmp/ci.yml)`.
Text copied from an agent's message, a code block's copy button, a selection in a log and **Copy details** leaves out control characters, such as the escape codes a terminal would act on, the marks that turn text around (U+202A to U+202E, U+2066 to U+2069) and three characters that take no room (U+200B, U+2060, U+FEFF). **Copy details** also leaves out a terminal's whole color and title codes. Line breaks, tabs, emoji, and the joiners and direction marks that Persian, Indic, Hebrew and Arabic writing uses stay. What you copy from a field you typed in is copied as it is.
A web link in an agent's message opens in the browser. Rest the pointer on it to see the host and the whole address it opens. When the link's text shows an address or a host name and the link opens another site, or the text holds a hidden character, the real host follows the text in parentheses. A host written in other letters shows in its ASCII form (`xn--…`). Text that names a part of the same site (`example.com docs` for docs.example.com), or a file the link opens (`main.rs`), gets nothing added.
A picture an agent names in a message is shown only from a project's folder or a conversation's, and not through a link that leads out of it. The app decodes a picture a box wrote only when its file is at most 16 MiB and it has at most 32 megapixels, every frame of a GIF or an animated WebP counted; the pictures of one message may have 256 megapixels together. Otherwise the picture's place says why, as in **Picture too large to show** or **Too many pictures to show**. To draw such a picture the app opens its file once, off the window's thread, checks the bytes it read and decodes those. A file that is not the one it measured, or that the opened handle shows to be outside the folder, is not decoded, so a file a box puts in its place after the check is not drawn until it is checked itself. A picture you attached or named in your own message is shown at any size. A picture published with a pull request may have 16 megapixels.
A button that answers a task's decision works only for the question that was open when its message arrived. The app notes that question while you have written nothing after the message, whether or not the conversation is on screen, and keeps it with the conversation: after the app restarts, the button still answers that question and no later one. A button the app could not note a question for answers nothing and tells you to ask the agent again: one in a message that arrived while the app was closed, or one in a conversation from before the app kept this, further back than the agent's latest answer.
Scrolling up or selecting log text pauses the view while new lines arrive. **Jump to
latest** shows how many complete lines arrived and resumes following the output.

## Building

The desktop build pins Rust 1.101.0. GPUI 0.3.0 does not build
with 1.97.1. `run` uses the toolchain in `~/.cache/coop-gui/rust` when that folder exists, and
your own `cargo` otherwise.
The build needs the Xcode Command Line Tools and not a full Xcode: the Metal shaders are compiled
when the app starts.

`run` also builds a local history reader with the Go toolchain used by co:op.
The first build compiles about 400 crates and writes about 1.5 GB to `gui/target`.

## README screenshots

From the repository root, run `make readme-shots` on a Retina Mac with `jq` and
at least 1600 × 980 points available. It builds the app, renders the views with
sample projects in a temporary home and checks every frame before replacing
the gallery in `.github/assets/`. Each filename includes part of the image's
checksum. The script updates both README links when an image changes so
open previews load the new file. Review the images and captions together.
Check that the open task shows the agent conversation and that Screens shows
all four pairs. Compare should highlight changes in the website link preview.

`make readme-shots-check` checks the links, PNGs, desktop sources and the two
website previews without starting the app. It flags even a source change with no visible effect.
The charts, clocks and sample agents move between captures.

## Checking it

From `gui/` with the same Rust toolchain as `run`, run the focused tests and the window check.

```sh
go test ./blocked
go build -o target/debug/coop-network-history ./blocked
make -C .. desktop-unit
cargo build --locked
target/debug/coop-gui --selftest
target/debug/coop-gui --demo --page network --shot /tmp/network.png
target/debug/coop-gui --demo --page network --scope ledger:loop --shot /tmp/one-agent.png
```

`--selftest` requires the development build with the default `shots` feature. It opens a hidden window on simulated data, sends it real clicks and key presses, and
checks what the view did: the Overview's figures and limits opening their pages, narrowing to a
project and to an agent, navigation, opening and closing
a task, typing and sending an answer, opening a container's log, stopping and starting a
project's services, checking and merging a fork, signing a branch, pushing one branch and then
every branch with the confirm before each, commenting on a commit and sending the comment as a
task, asking a fork's agent for changes and reading its answer, the shortcuts,
how coop's check output and file list are read, the arguments each editor gets, and that a
hostile argument stays quoted. `--shot` renders one frame of a page to a PNG without showing a
window.

More checks act for real, so they are run by hand:

```sh
target/debug/coop-gui --answer-test "25 rows" /path/to/a/throwaway/project
target/debug/coop-gui --checks-test myfork /path/to/a/throwaway/project
target/debug/coop-gui --land-test myfork /path/to/a/throwaway/project
target/debug/coop-gui --push-test /path/to/a/throwaway/project
target/debug/coop-gui --comment-test "Say why the limit is five" /path/to/a/throwaway/project
open -n target/co-op.app --args --notify-test
```

- `--answer-test` answers that project's first blocked task through the window and prints what
  coop said.
- `--checks-test` runs that fork's checks through the window and prints how the Checks tab reads
  the output. It changes nothing.
- `--land-test` merges that fork through the window, which changes the project's branch, deletes
  the fork, and signs the commits if you sign commits.
- `--push-test` signs (if you sign commits) and pushes that project's branch through the window.
  Give the project a throwaway remote on this Mac, because the commits do get pushed, and
  `coop sign` uses your signing key. The app refuses a plain folder path as a remote, so point a
  throwaway global config (`GIT_CONFIG_GLOBAL`) at a stand-in ssh, as `gui/src/git/tests.rs` does.
- `--comment-test` comments on that project's newest commit that closed a task and sends the
  comment, which adds a task to its queue.
- `--notify-test` posts one test notification and quits.

`COOP_GUI_SETUP=welcome`, `first`, `stopped`, `building`, `connect`, `review`, `prepare`, `ready`,
`shallow`, `shallow-fork`, `shallow-auth` (after Fetch the full history failed for sign-in, with
**Fetch in a terminal**) or `add` shows that stage of a first launch for `--demo --shot`, from a plan saved from a real project in
`fixtures/setup-plan.json`. `new-project`, `new-project-ready`, `new-project-exists` and
`new-project-failed` show the New project form empty, filled in, on a folder that holds files, and
after the folder could not be made; `clone`, `clone-ready`, `clone-refused`, `clone-running` and
`clone-failed` show Clone from a URL the same way; nothing on the Mac is looked at. `apple-update` (Apple Container too old), `check-failed` (co:op could
not check the Mac: the runtime line's notice with Check again), `tools-other` (missing tools the page does not add by itself, with their
buttons), `uncommitted` (setup files not committed yet) and `commit-failed` (their commit failed
because Git could not sign it) and `commit-unchecked` (every setup file is committed, but co:op could not read the
last commit), `read-failed` (co:op could not read the project), `tool-versions-failed` (committing
.tool-versions alone failed), `tools-check-failed` (the check of the tools in the built sandbox failed) and
`tools-fix-failed` (adding a missing tool stopped at a failed rebuild) show those problem lines, each
reason in the shared notice under its line. `--setup-test <folder>` sets a real folder up the way the page does
and checks coop then has nothing left to write. Give it a scratch folder and throwaway
`XDG_CONFIG_HOME` and `XDG_STATE_HOME`.

`--land fork:<project>/<name>`, `--land branch:<project>` or `--land commit:<project>`, with
`--tab summary`, `commits`, `checks`, `files`, `activity` or `output`, opens the Review page there, for `--shot`.
`--land commit:<project>/<text>` opens the project's newest commit whose subject holds the text.
`--comment <row>:<text>` puts a comment on a row of the open diff, and `--compose <row>` opens
the comment field on one. `signing=off` or `signing=key` in `COOP_GUI_TASKS` stages a person whose
Git does not sign commits, without or with a signing key. `checkout=<project>` opens that project's
Uncommitted changes over the open fork; after `merge-dirty=<project>/<fork>` it holds the simulated
files that stopped the merge. `actions-jobs=<n>` opens the GitHub Actions jobs panel on Review with
`n` simulated jobs (12 when no number follows), read from no GitHub; the first commit not yet
pushed shows the same checks mark, and `key=escape,hover=<x>x<y>` on it shows the card a rest opens. `no-checks` stages a project that names no checks
on the open fork's Checks tab, where **Ask for checks** files a task for it. `merged=<project>/<fork>`
finishes that fork's merge and opens the branch with the note that offers the push.
`users=writing`, `users=answered` or `users=missing` asks the open fork's agent what changes for
the person's users, and shows the Summary while it writes, after it gave the two lines, or after an
answer without them.
In `COOP_GUI_TASKS`, `queue=|<text>|<text>` sends each text in the open conversation while its
agent works (after `thread=working`, `agent=working` or, on Review, `chat=working`; an empty one
sends what is typed), `queue-stop` presses Stop, `queue-edit=<n>` opens a queued message for
editing and `queue-now=<n>` (or `queue-now=all`) presses Send now (or **Send all now**). `thread=failed` (a sign-in) and `thread=crashed`
show a stopped agent. `opening=<title>` shows the panel of a task just filed while it waits to be listed, and
`opening-late=<title>` that panel after the wait ran out. After `open=<title>` of a blocked task,
`answer-sending` holds its answer as being sent, until the window closes, and `answer-refused` (or
`answer-refused=<reason>`) shows coop's refusal of it. `stuck=<title part>` gives that task a claim whose session has ended, with its
**Free this task** button. `said-files=<folder>` puts messages that
name files in that folder in the project conversation, with one file missing; `hover=` and
`click=` then rest on or press a tag. `dock=<pt>` sets the drawer height a person dragged earlier,
before `agent` opens the drawer: a short window draws it shorter so the page keeps 240 points.
The pointer and key steps in `COOP_GUI_TASKS` run in their order, in window points:
`hover=<x>x<y>` (rests there first, and again in its place after earlier steps, over what they drew), `click=<x>x<y>` (also `right-click=`, `cmd-click=`, `shift-click=`),
`wheel=<x>x<y>x<dy>` (or `wheel=<x>x<y>x<dy>x<dx>`, which also turns it sideways), `file-over=<x>x<y>` (a file from Finder held
there and not let go, as the system reports a real drag, so the area that would take it lights), `type=<text>` and `key=<name>`. `key=` presses and releases one key:
`tab`, `shift-tab`, `escape`, `enter`, `up`, `down` or `settings` (presses Command-comma, which opens Settings), or a
daily shortcut: `cmd-n`, `cmd-shift-n`, `cmd-f`, `cmd-p` (opens the switcher), `cmd-r`, `cmd-w`, `cmd-/`, `cmd-enter`, or `cmd-up` and `cmd-down` (the viewer's previous and next change). After `settings`, `updates=off`, `checks` or `on`
stands in for the updater the demo lacks, so the sheet shows its update options in that state. A `key=tab` after a click shows that
control's focus ring in the shot. After those steps `wait=<seconds>` (at most 900) lets what they started go on that long
before the shot; then `then-say=<text>` sends that text in the open task's conversation, `then-as=<agent>` first changes
its agent, and `then-wait=<seconds>` gives the answer that long. Before saving the frame, the picture viewer waits for
its pictures and their comparison. In the demo, Screens also waits for its thumbnails to load. After 10 seconds the app
saves nothing and names the pictures still loading. A comma ends a step, so a typed text cannot hold one.
A step name that `COOP_GUI_TASKS` or `COOP_GUI_DO` does not know stops the run before a window opens, in screenshot
and self-test mode alike: one line names the variable and the step (never its value), and the app exits with status 2.
`COOP_GUI_DO=settings` opens the Settings sheet; `settings:configuration` or `settings:reader`
shows that runtime problem and `settings:changed` another runtime chosen than the one running.
`settings:keyboard` and `settings:dictation` open that page and `settings:find:<words>` searches.
In the demo, `COOP_GUI_DO=loadout:presets` opens the table. `loadout:presets-<state>` shows
`row`, `lead`, `new`, `model`, `effort`, `agent`, `helper`, `cross`, `can` or `empty`.
`COOP_GUI_DO=pr-preview` with `--land fork:<project>/<fork>` opens that fork's pull request panel
while its preview is prepared. `COOP_GUI_DO=pr:<state>` on simulated data builds that fork's pull
request in memory, with no git, gh or network: the panel as `draft` (title and summary filled),
`drafting` (a summary being written), `summary-error`, `failed-preview` (no preview could be made),
`changed` (the fork changed under it), `unavailable`, `publishing`, `publish-failed`, `existing` (an
open pull request whose description is updated), `closed` (Reopen PR), `push` and `pushing` (commits
to send to an open one) or `merged`; the header as `published` (the title links to GitHub),
`incoming` (Get the latest), `pulling`, `diverged` (Versions differ, Open on GitHub), `ahead` (Push
commits…), `reopen`, `merged-tip` (Delete locally…), `verifying` or `unchecked` (Not checked, Check again). `publishing`,
`pushing` and `pulling` hold until the window closes.
`COOP_GUI_DO=push` on simulated data pushes every branch that waits; `push:<project>` pushes that one
branch, signing first when it has unsigned commits (`dispatch`); `push-refused:<project>` ends that
branch's push as the remote refuses it for commits this Mac lacks, with Update from the remote as its main button.
`push-auth:<project>` ends that branch's push as Git needs a password it cannot ask for, with **Push in a terminal** beside the reason.
`new-branch:<project>` makes that branch follow no remote branch yet, with one origin, so Push publishes it;
`new-branch:<project>:none`, `:several` (none named origin), `:local` (a folder) or `:unborn` (no commit yet) show why Push is disabled;
`:submodule` ends that branch's push as published from a submodule, with **Copy the command** beside the notice.
`pulling:<project>` holds that project as an Update from the remote does, until the window closes: its
branch's actions wait and say why.
`COOP_GUI_DO=fork-edits` with `--land fork:<project>/<name>` shows that fork's own uncommitted
edits; on simulated data they are two sample files.
`blocked=<project>:203.0.113.7` in `COOP_GUI_TASKS` opens the blocked panel for an address tried on
several ports.
`blocked=<project>:docs.example.org` opens it on a Mac where coop has no filtered run recorded:
the empty state "Nothing is recorded for this site yet", from coop's real answer.
`problem` in `COOP_GUI_TASKS` stages a status read that timed out, as an Overview notice, and
`problem=<text>` one with that text. `fresh` leaves one project as first setup leaves it: no
runs, boxes, forks, needs, commits, backlog, network sessions or recorded runs, and only the setup task; `fresh=open` also opens that task, as
setup does. `no-needs` leaves nothing waiting for the person, for the empty Needs you page.
`diagnostics` opens Diagnostics, and `diagnostics=events` fills it first with simulated events
(repeated readings, failures, warnings, startup steps), held in memory only; the failed project
checks keep their output, so a `click=` on that row opens it in a console tab. `stalled` makes one running agent's task show no change for three hours, so
the Overview lists that run first with its reason. `quiet` stops every run, so their boxes and all traffic stop too, and makes the first
project's first Todo task wait an hour, as coop's `not_before` does; `quiet=<label>` also gives that
task the label.
`offline` shows the window as it is while this Mac has no network.
`unread=<hours>` marks the needs of the last that many hours unread, five when no number follows,
as a live window does after a night away.
`disk=<GB>` gives this Mac that much free disk space, 4 GB when no number follows, so the
low-disk warning shows.
`serve-uses=<project>` opens a dev server's review that also starts two `uses:` dependencies, and
`serve-downloading=<project>` one still being read while coop downloads a service image.
`preview=<project>[:<fork>]` presses Start preview on the page shown, its review beside it (`preview=ledger` and `preview=orbit-web:calendar` wait for network access, so they open the approval panel on Network, and an Approve there goes on with the start; a review names the network mode the project's simulated policy approved);
`preview-starting=…` stages an approved start before its box serves, `preview-running=…` gives the
preview's box two addresses, and `preview-failed=…` a start that failed. The simulated atlas-api has a dev server.
`merge` asks the Review page's merge, before its second press. `agent=preview` has the agent offer a
preview of fork quota and of a fork atlas-api does not have, which draws no button.
`agent=mcp` has the agent ask for an MCP server, and for one whose address co:op does not take, which
draws nothing.
`agent=md` has the agent answer with the markdown file `COOP_GUI_MD` names, as `thread=` does in a task.
`COOP_GUI_FIRST_READ=1` runs an Auto review on the open fork, for its findings; `running`,
`nothing` or `failed` shows one under way, one that found nothing or one that failed.
`drafting=on` in `COOP_GUI_TASKS`, after the clicks that stage files, shows Uncommitted changes
writing a commit message.
`COOP_GUI_DIFF=<file>` shows that file's diff, for example `git show` output, in place of every
simulated one. `COOP_GUI_DIFF=kinds` shows a sample with a binary, a renamed, a deleted, a
mode-only, an empty and a new file, a last line with no newline, tabs and wide characters, and a
line with hidden and reordering characters (drawn by their code, `<U+202E>`) above an emoji
sequence that draws whole; `COOP_GUI_DIFF=long` one file with 3,000 changed lines. With `COOP_GUI_DO=fork-edits`, `kinds` also
adds a mode-only change, a lost final newline, that hidden-character line, a staged rename and three
read-only files whose names fail the check (a newline, and two that are not valid UTF-8) to the
fork's own edits.
`COOP_GUI_GROW` gives the simulation more than it has, for a picture of a crowded page: a comma
list of `runs` (twenty more boxes in one project), `long-name` (a need from a project with a
60-character name), `accounts` (twenty accounts), `providers` (a fifth provider), `needs`
(thirty more needs of every kind), `hosts` (sixteen more hosts on the network map),
`net-runs` (forty ended network runs), `ports` (five ports on one database) and `low-ports` (five ports on
a database whose ports menu opens near the bottom of a 720-point window). `consoles=<n>` in `COOP_GUI_TASKS` opens that many
command tabs (`consoles-failed=<n>`: the one before the last fails). `work=running` stages background
work for the bottom bar's list (two running, one finished), `work=failed` one failed the person has not
seen, `work=seen` the same once seen, and `work-list` opens the list. And `picker=<dir>` opens the screenshot viewer on that folder's pictures, choosing one to compare.
`shots=<a>;<b>` opens the viewer on those files, then `compare`, `change=<n>` (go to change n),
`note` (a box drawn for a comment on a task's picture; `note=fork` on a fork's; `note=ready` takes
comments with no box drawn, for a `click` on a change) and
`send-note=<text>` (add the comment).
`bare=<project>` in `COOP_GUI_TASKS` takes every label off that project's tasks and drops its
releases, for the Tasks toolbar with no label row.
`warn=<text>` and `say=<text>` in `COOP_GUI_TASKS` raise a failure or a success toast, and
`update=offered` or `update=ready` shows the sidebar's update row; it stays while a sheet opens and closes,
as the simulated data has no updater to read again.
`details` in `COOP_GUI_TASKS` opens the New task form's Details fold.
`release=<tag>` or `release=unreleased` picks that release on the Tasks page, and `releases` opens
the Release menu.
`worktree-wait=<project>` adds a Git worktree `<project>-rollout` under that project, with no tasks
of its own; choose its sidebar row to see the project's tasks on the Tasks page. `empty` clears every
project's tasks, for the board of a scope with none.

## The code

| File | Holds |
| --- | --- |
| `src/main.rs` | Launch options, menus and window setup |
| `src/selftest.rs` | Native interaction checks against simulated data |
| `src/probes.rs` | Live checks that can change a disposable project |
| `src/model.rs` | The data every page shows, and formatting |
| `src/live.rs` | The real machine: the commands above, parsed |
| `src/demo.rs` | The simulated machine |
| `src/ui.rs` | The window shell, navigation, the rail, the header, the console and agent drawers, and the `Shell` actions no single page owns |
| `src/pieces.rs` | The shared display pieces: icons, the notice, tooltips, panels, chips and tags, figures and stat tiles, empty and loading states, menu cards, the floating and confirm cards, pickers and message cards |
| `src/scroll.rs` | `Scroll`, the shared scrollbar, the `Scrolled` trait and which area the wheel moves |
| `src/controls.rs` | Buttons in three sizes (`ButtonSize`) with ghost, split and disabled forms, icon buttons in three sizes (`IconSize`) with a quiet form, 24-point remove marks, segmented controls in two sizes with a disabled segment, tabs with a count, a mark that says its meaning and a disabled form, keyboard focus, menus, filters and side panels |
| `src/input.rs` | Editing, selection, clipboard, links and selectable output |
| `src/keys.rs` | The one table of the keys the window teaches: the keys line, the shortcut guide's first group |
| `src/files.rs` | Project attachments and replacing saved files |
| `src/queue.rs` | Messages queued while an agent answers, by conversation |
| `src/setup.rs` | Asking coop for a project's setup plan, readiness and apply |
| `src/onboard.rs` | The welcome page's and the setup page's state and actions |
| `src/shelltool.rs` | The optional `coop` link for a terminal |
| `src/updater.rs`, `src/ui/settings.rs` | Sparkle, update eligibility, About and Settings |
| `package.sh` | The release build: bundle, signature, disk image, notarization |
| `src/views/` | One file per page |
| `src/charts.rs` | Sparklines, the scrolling throughput chart and the boundary diagram |
| `src/theme.rs` | Colors, fonts, icons and the size scales (text, spacing, radii, heights, icons), from `brand/DESIGN.md`; its test keeps literal sizes on the scales |

The Inter fonts in `assets/fonts` are static cuts of `site/assets/fonts/InterVariable.woff2`.
The lockup in the rail and the app icon come from `brand/assets`. The provider marks in
`assets/marks` are the four that `site/index.html` already ships.
