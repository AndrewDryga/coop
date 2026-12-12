# coop-gui

A desktop window onto co:op, built on [GPUI](https://gpui.rs). It shows what the `coop` on this
Mac reports: what is running, what waits for a person, each project's task folders, what each box
reaches on the network, the containers co:op runs, and how much of each account's limit is used.

This is a prototype to look at. It is not part of the Go build, the gate or a release.

## Run it

```sh
gui/run            # this Mac's real state
gui/run --demo     # simulated data, so every view moves
```

`run` builds the app, wraps it in `target/co-op.app` and opens it. The switch at the bottom left of
the window, or cmd-d, changes between this Mac and the simulated data while it runs. Simulated data
is labeled in the window, and its loops finish a task about every minute, which real ones do not.

| Key | Does |
| --- | --- |
| cmd-1 to cmd-7 | Overview, Needs you, Tasks, Review, Network, Boxes, Accounts |
| cmd-d | Switch between this Mac and simulated data |
| cmd-w, cmd-q | Close the window and quit |

The rail lists every project and, under each one, the agents running in it. Click a project or an
agent to narrow every page except Accounts to it. "All projects", or the × beside the name in the
header, widens it again. On the Network page a click on a box in the diagram narrows to that box.

A running agent's facts are one pill with sections: the kind of run with its step (three pips
for work, gate and review), the roles its preset gave it, and the model and account. Rest the
pointer on a section to read what it means.

A role's name is whatever its preset calls it, so the name never picks an icon. The icon is the
role's mode, which coop defines: an eye for `consult` (it reads and answers), a pencil for
`delegate` (it may edit files). The name is in the tooltip, with the role's model, and it shows
beside the icon while that role works.

On the Overview, each of the four figures at the top opens the page behind it: Boxes, Needs you,
Review and Network. The Account limits panel lists the four accounts nearest to stopping work: an
account that needs a sign-in first, then the fullest limits. Each line shows the one limit that
account will reach first and when it resets. Point at a line to read all of that account's limits,
or click it to open Accounts. The scope does not narrow this panel, because accounts belong to
this Mac and not to a project.

To choose the projects yourself, pass their paths: `gui/run ~/Projects/os/coop ~/Projects/emisar`.
Without paths, the window lists the six projects co:op ran in most recently.

## What each page reads

The window runs `coop` and reads the JSON it prints. It keeps no state, so closing it stops
nothing. It needs a coop with these JSON forms: `coop status --json`, and `--json` on
`coop fork review`, `coop net`, `coop credentials`, `coop usage` and `coop tasks add`.

| Page | Reads |
| --- | --- |
| Needs you | Blocked tasks and their `decision.md`, `coop fork ls --json`, `coop credentials --json`, `coop prompt`, refused hosts of live runs |
| Tasks | `coop tasks watch --json` per project, then `task.md`, `state.md` and `decision.md` of the task you open |
| Review | `coop fork ls --json` for the forks, `coop fork review <name> --json` for the fork you open, `coop fork logs <name>` while its Activity tab shows, `coop tasks watch --json` for the tasks a fork was given, `git log @{u}..HEAD` for commits not pushed, `git log --numstat` and `git show` for commits that closed a task |
| Network | `coop net runs --all-projects --json`, `coop net watch <run> --json` for each live run, `coop net inspect <run> --json` for the newest finished one, `coop net --json` for each project's approved rules, `coop net check <host> --json` for each agent's provider access |
| Boxes | `docker ps` and `docker stats`, filtered to co:op's containers, and `docker logs --tail 300` for the container you click |
| Accounts | `coop credentials --json` and `coop usage --json` |
| Overview | All of the above, `coop status --json` for the boxes running and who works in each, and `git log` for commits that carry a `Coop-Task` trailer |

## The policy on the network map

The map shows what the policy allows as well as what was used. A host a box reached is filled.
A host the policy allows and nothing has used is outlined and says "Allowed, not used". With a
project selected and no box running, the map is that project's whole allowlist: what its next run
may reach.

- A project's rules are the ones `coop net` lists, and the sentence above the map is coop's own.
  When `coop net` says new runs need your approval, the sentence says so and Needs you gets an
  item that opens the approval panel. The panel shows the review `coop approve --json` prints:
  the network mode, the rules, secrets and SSH hosts added or removed, and the file access in
  coop's own display form. Approve runs `coop approve --digest <digest> --yes` with the digest of
  the review shown, so a project changed since then is refused and the panel shows coop's reason.
  Decline saves nothing. A review coop answers only at a terminal (`needs_terminal`, or services
  that need rules) shows coop's reason and a button that runs `coop approve` in the console.
- Provider hosts carry the mark of their agent. The window asks `coop net check` about each host
  the networking guide lists for an agent, and shows only the ones coop confirms.
- With a box whose agent is known, only that agent's provider hosts are listed. With none, every
  agent's are, because any of them may run next.

On the throughput chart, each blocked attempt is a dotted red line at the moment it happened.
Point at one to see the host, the box that asked and the reason. Attempts a few pixels apart
share one line and one popup. Where samples are missing the line breaks; it is not drawn
straight across the gap.

In the Connections list, the size of each connection sits in front of a faint graph: the rate
between that box and that host in the 30 seconds before the connection.

## Landing work on the Review page

The Review page follows work from a fork to the remote:

1. **Forks.** A fork opens like a pull request, with four tabs.
   - **Summary**: the project tasks the fork was given, each with where it stands and, until it
     is finished, its subtasks; the commits; what coop and the agent say; and the files, each with
     how it changed and the size of the change. A click on a file shows it in the diff.
   - **Files changed**: the diff. A file's **Open** button opens it at its first changed line.
   - **Checks**: what the fork goes through before it lands (below).
   - **Activity**: what this window did to the fork, and the fork's own loop output.

   Everything about the fork's commits is what `coop fork review` prints. The window never runs
   Git inside a fork's folder, because an agent can leave Git settings there that run code.
2. **Run checks** runs `coop fork review <name> --stat --gate --json`. It rebases a temporary copy onto
   your branch and runs the project's checks, and changes nothing.
3. **Merge** asks first, then runs `coop fork merge <name> --yes`. coop rebases the commits, runs
   the checks, signs the commits if you sign commits, moves your branch forward and deletes the
   fork. `--yes` answers both of coop's questions, which is why the window asks its own.
4. **Not pushed.** After a merge the window opens the project's branch: the commits its upstream
   does not have, each marked signed or unsigned. **Sign and push** asks first, then runs
   `coop sign` if a commit is unsigned and `git push`. **Sign** only signs. The button beside the
   "Not pushed" heading does the same for every branch listed, one project after another, and
   stops at the first one that fails.
5. **Shipped.** Commits that closed a task, each with its diff.

A sign and a push print into the branch's Activity tab as they run. Every command's output goes to
a file in `~/.cache/coop-gui/run` and not to a pipe, so the command finishes even if the window
closes while it runs.

A change's size is shown as lines added and removed and five squares: green for the share that
was added, red for the share removed. A side that changed anything keeps one square.

A button that cannot be pressed says why when the pointer rests on it.

### The Checks tab

The tab lists what a fork goes through before it lands, and how each stands:

| Check | Where it comes from |
| --- | --- |
| Rebase onto your branch | The last **Run checks** or merge from this window, else the fork's last check run |
| Each project check | The same run, one line per check with its name, command and result. Before any run, the fork's `last_checks` from `coop status --json`, else the project's `checks.list` |
| Changes that need your review | What `coop fork review` flags in the change |
| Uncommitted work | `coop fork ls` |

A `gate:` that names its checks (`lint: make lint`) gets one line per name. A one-command `gate:`
gets one line, "Project checks".

Click the rebase or a check to read that step's output. **Run checks** runs
`coop fork review <name> --stat --gate --json`: each check's result and time come from its
`checks.list`, and its output from what coop prints on stderr as it runs. A merge has no JSON
form, so its output is split at the lines coop prints for each check ("Running <name>: …" or
"Running: …", then "✓ <name> passed in …" or "✗ <name> failed in …"). The fork's last check run,
from a review or a merge outside this window, has results but no output.

A run is kept for as long as the window is open. When the fork gets a newer commit, the tab says
the run is out of date. A fork whose last run failed reads "Checks failed" in the list until then.

## Comments for an agent

Click a line in any diff on the Review page to comment on it. A comment stays under its line,
and nothing is sent until you press the button above the diff. All the comments on one commit or
one fork go together.

- **On a commit that is on the branch**, **Send as a task** runs `coop tasks add` in that project.
  The task names the commit and the task it closed, and quotes each comment with its file, line
  and the line's text, because the agent that takes the task has not seen this window. The line
  above the diff then names the new task and opens it on the Tasks page.
- **On a fork that is not merged**, **Request changes** sends the comments to the agent that
  works in that fork. It opens the fork's own session in a terminal (`coop fork <name>`) and puts
  the comments on the clipboard, written as one message, for you to paste there.
- After that the fork reads "Changes requested" until it has a new commit. The Summary tab then
  lists your comments and says for each one whether its line changed since. The window reads the
  open fork again whenever `coop fork ls` shows it changed.
- **Copy** puts the comments on the clipboard as text, for any other agent.

Comments are kept while the window is open and are not written to disk.

## What it changes

- **Send answer**, on a blocked task, runs `coop tasks unblock <id> <answer>` in that project. The
  answer is passed as one argument; no shell reads it.
- **Merge**, **Sign** and **Sign and push**, on the Review page, as described above. A push runs
  with `GIT_TERMINAL_PROMPT=0`, so Git fails and says why where it would have asked for a
  password. The branch then offers **Push in a terminal**.
- **Send as a task**, above a commit's diff, runs `coop tasks add` in that project. Each comment
  is its own argument; no shell reads them. **Request changes**, above a fork's diff, opens a
  terminal that runs `coop fork <name>` and writes to the clipboard.
- **Sign in** and **See how to allow** open a terminal in the project and run their command there,
  because those commands ask questions. The command is written to a `.command` file in
  `~/.cache/coop-gui/run`, which macOS opens in the terminal app set for such files. An item in
  Needs you shows no command; its button says what it does when the pointer rests on it.
- **Stop services**, on a project's line on the Boxes page, runs `coop down` there. It stops the
  project's Compose containers and keeps their volumes. **Start services** opens a terminal and
  runs `coop up`, which can ask for approvals.
- **Stop**, on a running fork, runs `coop fork stop <name>`. The fork's work and its task stay.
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
  changes by itself about 14 seconds later, with one new commit. A real one answers after you
  paste the comments.

When it runs from the app bundle on this Mac's data, a new item in Needs you raises a macOS
notification. Items already waiting when the window opens do not.

## What it does not do

- It has no event stream to listen to, because co:op has none yet. It polls: a folder's
  modification time decides when a slower command runs again, and `coop usage` runs every five
  minutes.
- It shows a running box's tokens and cost only on simulated data: coop does not record them
  while a box runs. Its agent, model, account, roles and stage come from `coop status --json`.
- It names the task a live box works on only when its project has exactly one claimed task.
- It reads container figures from Docker directly, because co:op has no command for them.
- The answer field takes typing, backspace, paste and enter. It has no cursor movement or
  selection.
- It does not reopen the finished task a commit closed, because coop has no command for a
  person to do that. Comments on a landed commit become a new task that names the old one.
- It does not hand a fork's agent your comments without you: coop has no command that sends a
  fork a message, so you paste them into its session.
- It does not show the agent's reply to a comment. It shows whether the commented line changed.
- It keeps a fork's check output only while the window is open. coop records each check's result
  and time (`last_checks`), not its output.
- It does not delete a fork without merging it or merge with `--force`. Those stay in the
  terminal.
- It does not stop or remove one of coop's own helper containers. coop starts and removes them
  itself, so the Boxes page folds them into one line and only shows them.
- It does not stop a loop that runs in your own checkout, because coop has no command for that.
- It cannot cancel a check or a merge once started.

## Building

GPUI follows the newest stable Rust. Version 0.3.0 builds with Rust 1.100.1 and does not build
with 1.97.1. `run` uses the toolchain in `~/.cache/coop-gui/rust` when that folder exists, and
your own `cargo` otherwise.
The build needs the Xcode Command Line Tools and not a full Xcode: the Metal shaders are compiled
when the app starts.

The first build compiles about 400 crates and writes about 1.5 GB to `gui/target`.

## Checking it

```sh
target/debug/coop-gui --selftest
target/debug/coop-gui --demo --page network --shot /tmp/network.png
target/debug/coop-gui --demo --page network --scope ledger:loop --shot /tmp/one-agent.png
```

`--selftest` opens a hidden window on simulated data, sends it real clicks and key presses, and
checks what the view did: the Overview's figures and limits opening their pages, narrowing to a
project and to an agent, navigation, opening and closing
a task, typing and sending an answer, opening a container's log, stopping and starting a
project's services, checking and merging a fork, signing a branch, pushing one branch and then
every branch with the confirm before each, commenting on a commit and sending the comment as a
task, asking a fork's agent for changes and reading its answer, the data switch, the shortcuts,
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
- `--push-test` signs and pushes that project's branch through the window. Give the project a
  remote that is a folder on this Mac, because the commits do get pushed, and `coop sign` uses
  your signing key.
- `--comment-test` comments on that project's newest commit that closed a task and sends the
  comment, which adds a task to its queue.
- `--notify-test` posts one test notification and quits.

`--land fork:<project>/<name>`, `--land branch:<project>` or `--land commit:<project>`, with
`--tab summary`, `files`, `checks` or `activity`, opens the Review page there, for `--shot`.
`--comment <row>:<text>` puts a comment on a row of the open diff, and `--compose <row>` opens
the comment field on one.

## The code

| File | Holds |
| --- | --- |
| `src/model.rs` | The data every page shows, and formatting |
| `src/live.rs` | The real machine: the commands above, parsed |
| `src/demo.rs` | The simulated machine |
| `src/ui.rs` | The window shell, the rail and shared pieces |
| `src/views/` | One file per page |
| `src/charts.rs` | Sparklines, the scrolling throughput chart and the boundary diagram |
| `src/theme.rs` | Colors, fonts and icons, from `brand/DESIGN.md` |

The Inter fonts in `assets/fonts` are static cuts of `site/assets/fonts/InterVariable.woff2`.
The lockup in the rail and the app icon come from `brand/assets`. The provider marks in
`assets/marks` are the four that `site/index.html` already ships.
