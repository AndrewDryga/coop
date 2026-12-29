# The box

The box is the container your agent runs in. co:op mounts a private copy of your project
at the same path it has on your computer, and does not mount your home folder or SSH keys. Networking is
filtered by default, inside or outside a co:op project, so the box reaches only the agent's
provider and the destinations you approved:

```bash
coop claude                   # filtered, the default
coop claude --egress open     # unrestricted access
coop shell --egress offline   # no network
```

See [network modes](networking.md#network-modes). For an overview, see [the
sandbox](https://coop.dryga.com/docs.html#sandbox), [hiding
secrets](https://coop.dryga.com/docs.html#secrets) and [toolchain and
services](https://coop.dryga.com/docs.html#toolchain).

## What the box protects

A box keeps the agent out of most of your computer while letting it work on the files you
share. In a writable checkout, your editor sees the agent's edits as soon as it saves them.
Review [what your tools may run](#your-checkout-and-git) before using them on those edits.

| What you share | What that lets the agent do |
|---|---|
| A [provider folder](agents.md#where-agent-settings-live) | Resume a conversation and propose changes to [personal settings](agents.md#personal-agent-settings), roles and skills. Use `coop approve` to review those changes. Editor sessions keep their settings when you switch accounts. |
| The [task queue](loop.md) | Built-in workers and interactive agents read the queue and use task tools to update it. Each assignment gets private copies of `tmp/`, `screenshots/` and `artifacts/`. Use [`coop tasks unblock`](loop.md#when-a-task-needs-your-decision) to record your answer. |
| [Network access](networking.md#network-modes) | Send data to destinations the mode allows. With open access the agent can choose the destination. |
| An [API secret](secrets.md#api-secrets) | Make the requests you approved. The box sees a stand-in and co:op supplies the token for matching requests. An approved write can change real data. Check the method and path in `coop approve`. |

co:op trusts your computer, the runtime and programs running as you. A program with your file
access can change your settings outside the box. On Docker, [containers share a Linux
kernel](https://docs.docker.com/learn/content/what-is-a-container/). A flaw in that kernel can
affect other boxes on the same system. [CPU and memory limits](configuration.md)
apply to individual boxes. Several boxes can still compete for resources, including disk
space for [temporary build files](loop.md).

If you want to review changes before they reach your checkout, start an
[isolated fork](forks.md#isolated-write-forks). In a shared checkout, an editor or
another host tool may load a change while the box is still running. The
[Git summary](#what-changed-in-git-while-a-box-ran) appears when the box exits.
Check which [filesystem protection](secrets.md#how-hiding-works) the box uses.
The read-only Git and agent settings listed below depend on kernel protection.

## The project's cache volume

Each project has its own `~/.cache` volume, which keeps downloads between runs, so one project's
box cannot change the modules another project's box uses. An ordinary fork shares its project's cache.
Each isolated fork keeps its own downloads across runs. A new fork starts with an empty cache,
even if it reuses the same name. Checks have a separate cache for each candidate tree.
Rechecking that tree reuses its downloads. These caches can grow until you remove the fork.
The Dockerfile `coop init` writes keeps Go modules, NuGet packages, Cargo's crates, Gradle's and Maven's
downloads and the gems `bundle install` adds in this volume. Without it they would go to a folder that each run
starts without.

On [Apple Container](install.md#container-runtimes), one box of a project at a time uses the downloads of
Bundler, Cargo, Go modules, Gradle, Maven, NuGet, pnpm and uv in this cache. Each box there is its own
virtual machine and does not see another's file locks, which these tools rely on, so two that download at
once could damage the shared copy. A box that starts while another has them downloads its own, and co:op
removes those when the box ends. The launch output says so. That box needs access to the registries. If it
is offline, it has only the packages that the project itself holds, such as a `vendor` folder.
If you set pnpm's global virtual store or uv's `link-mode = "symlink"`, `node_modules` or `.venv` links into those
downloads, and the links break when the box ends. Install again to repair them. By default neither tool
makes such links.

Claude's MCP logs in `~/.cache/claude-cli-nodejs`
are not in the volume: each run starts with an empty log folder.

co:op labels each cache volume with its project's folder. Once a day, co:op checks those folders.
When one has been missing for 30 days, co:op removes the project's cache volume, its
[private folder](#private-folders-boxprivate) volumes and the `<project>-filtered` and
`coop-<folder>` images built from it, unless a container uses them, and the Docker networks its
boxes used to reach dev servers, unless a box is on them. It never removes the volumes of
the project's [services](#project-services), which hold its databases: `coop doctor` lists them
with the `docker volume rm` command that removes them.

A project on an external disk or network share counts as missing while that is not connected. After 30 days
co:op removes its cache and private folders too, with Docker and with Apple Container. The project's own
files stay as they are, and the next box starts with an empty cache.

On Apple Container, co:op removes the project's cache and private folders under `apple-cache` after the
same 30 days, unless a box has them. A folder that no box has used since an earlier co:op version stays
until you remove it.

A cache volume that an earlier co:op version created has no label, and stays until you remove it:

```bash
docker volume ls --filter name=coop-cache-
docker volume rm <volume>
```

## Scratch databases and /dev/shm

Put temporary files that a program syncs to disk often in `/dev/shm`, for example the SQLite databases
of a test run or Airflow's `AIRFLOW_HOME`. `/dev/shm` is memory, and everything in it is gone when the box stops.
Keep data you need later in the project or in a [service](#project-services).

```bash
export AIRFLOW_HOME=/dev/shm/airflow
```

`/tmp`, `~/.cache` and the project folder are on disk, so each SQLite commit there waits for the disk.
These are the median times of 60 single-row commits, measured on 2026-12-29 with Docker on macOS (OrbStack)
while the Mac was mostly idle:

| Folder | co:op box | Plain container, same image |
| --- | --- | --- |
| Project folder | 1.6 ms | 1.2 ms |
| `/tmp` | 3.7 ms | 3.3 ms |
| `~/.cache` | 4.0 ms | 3.6 ms |
| `/dev/shm` | 0.02 to 0.04 ms | 0.02 ms |

A commit in the co:op box took at most 0.5 ms longer than in the plain container.

Disk commits take much longer when the computer is busy: on a heavily loaded Mac, one took about 195 ms in `/tmp`
and 415 ms in `~/.cache`. Programs that commit many times as they start can then time out.

In a Docker box `/dev/shm` holds up to 1 GiB, or less on a small machine. To change that, set the box's memory
limit with [`COOP_MEMORY`](configuration.md#box-and-runtime) or `box.memory`: `/dev/shm` then gets a
quarter of the limit, between 64 MiB and 4 GiB. Files there count toward the limit.

## Private folders: box.private

Folders such as `node_modules` hold files built for one system. When the box installs Linux
packages into your checkout's `node_modules`, your Mac's tools can't use them, and the box can't
use the packages your Mac installed. `box.private` gives each folder it lists a volume of its own:

```yaml
# .agent/project.yaml
box:
  private:
    - node_modules
    - .next
    - apps/web/node_modules
```

co:op mounts each volume over its folder in every box of the checkout: `coop run`, `coop shell`,
agent and editor sessions, the loop and `coop up --serve`. The box installs its dependencies and
writes its build output in the volume, which keeps them between runs. The box never reads or
writes the folder on your computer. Each fork has volumes of its own, which start empty, and a
read-only box mounts them read-only. Listing a folder needs no `coop approve`, because the box
only gets an empty folder in place of one it could already change.

Two common tools need an entry when Git ignores their folder:

- Python: `.venv`. The box [hides ignored dot folders](#local-editor-settings), so
  `python3 -m venv .venv` fails with `Permission denied`.
- Rust: `target`. Cargo hard-links the programs it builds, and co:op can't copy a file with a
  second hard link back to your checkout. The command ends with `kept the private checkout`.

`coop init` lists them in the file it writes for a project with a `Cargo.toml`, or with a
`pyproject.toml`, `requirements.txt`, `setup.py` or `Pipfile`, at its root. When the root has none,
it lists the folder beside the topmost ones below it, such as `api/target`. A crate with a
`target` folder of its own, such as one the Cargo workspace excludes or one with its own
`[workspace]` table, gets its own entry. For a file that exists, `coop init` and `coop doctor` show
the line to add.

`coop init` doesn't list a folder that Git tracks files in. The box would see those files as deleted,
and an agent could commit that. Run `git rm -r --cached` on the folder and commit before you list it.

Recreating a fork with the same name gives it fresh private folders, even if cleanup of
the old fork stopped early. The first launch of an older fork may need to reinstall
dependencies. Its earlier volumes stay on disk until normal cleanup. The main checkout
keeps its existing volumes.

Once a box has used a private folder, removing it from the list would let the next box read
and write your computer’s files there. co:op keeps the folder private until you review the
change with `coop approve` or in the desktop app. If you replace `build` with `build/cache`,
the review shows that `build` will be shared and `build/cache` will stay private. The old
volume stays available if you put `build` back. Running boxes keep their original mounts.

After upgrading, the first launch with private folders records the current list. Check the
list before that launch if you changed it while using an older version.

Each entry is a folder path relative to the checkout. co:op creates a missing folder, and refuses
an entry that:

- is `.git` or `.agent`, or is inside one of them
- is a link or a file, or has a link in its path
- is hidden by `.coopignore` or a secret's name, or is inside a hidden folder. The volume already
  keeps your folder's files out of the box, so remove the folder from `.coopignore`.
- repeats another entry or is inside one

These boxes have no private volumes and see the checkout's own folder: boxes started with
`COOP_CACHE=0`, the checks `coop fork merge` runs on a rebased copy of the fork, and `coop eval`
trials. Project services don't get the volumes either. A [development stack](#development-and-loop-stacks)
that needs to write to the project gets a private copy without those folders.

co:op deletes a fork's volumes when it deletes the fork, and a project's volumes 30 days after its
folder is gone. List the volumes, and remove one the box can't write to because co:op stopped while
creating it:

```bash
docker volume ls --filter label=coop=private-folder
docker volume rm <volume>
```

## Piped input and terminals

`coop run` and `coop shell` pass piped or redirected input to the command. As with `docker run -i`
or `ssh`, the box reads that input as soon as it starts, even if the command never reads it. In a
shell `while read` loop, give each `coop run` its own input, or `coop run` takes the lines meant
for the loop:

```bash
while read -r pkg; do
  coop run -- go test "$pkg" < /dev/null
done < packages.txt
```

Linux takes at most 131071 bytes in one argument. co:op refuses a longer one, such as a long
`bash -c` script or an agent's `-p` prompt, before it starts the box. Put the text in a file in the
project: run a script with `coop run -- bash script.sh`, or name the file in the prompt.

An agent session, such as `coop claude`, a preset or `coop fork <name> <target>`, needs a terminal
and doesn't read piped input. Without a terminal, co:op refuses to start the box. Run one prompt,
or let a fork work through its tasks in the background:

```bash
coop claude -p "Fix the failing test"  # one prompt, then exit
coop fork docs claude -d               # tasks in the background
```

## Hiding secrets

co:op hides `.env` files, private keys and the paths you list in `.coopignore` from the box.
`coop secrets find` scans the files you would commit for secrets pasted into them, and
`coop secrets add` keeps your app's API tokens outside the box. See [secrets](secrets.md) for all
three and how hiding works.

### Folders co:op cannot read

A data folder of a database container is often readable only by another user. When Git ignores
such a folder and tracks no file in it, boxes and services start without it. An empty read-only
folder covers it, and the launch names it. Editor sessions leave it out of their
[private copy](integrations.md#what-runs-in-the-box).

A service whose own volume names the folder, such as `./pgdata:/var/lib/postgresql/data`, can use the
real one. co:op asks you, because it cannot list what is in the folder. Run `coop up` in a terminal, or
press Start services in the desktop app. After your yes, that service gets the folder with the
access in the Compose file. Boxes, other services and any other path to the folder keep the empty
one. The start names the service. co:op does not hide secret files in a folder you open this way.

Your approval is for that folder. If another folder takes its name, or the Compose file changes, the
service gets the empty folder until you approve again, as for a
[secret file](#secret-files-in-services). If the folder changes while services start, the start stops.
co:op does not check it when Docker restarts a container by itself. A service that mounts a folder
or file inside it is refused.

A service can also close a folder in its own copy of the project, as a database does with its data
folder. When your project ignores the folder, the service keeps it and starts again. Files in it no
longer sync with your project.

A file that the box could read elsewhere in the project may be a hard link to a hidden file in the
folder. co:op hides each file with a hard link it cannot find, and says how many there are and which
ignored folders hold most of them. pnpm can link every file in `node_modules` to a store outside the
project, so the box would get none of them. List `node_modules` in
[`box.private`](#private-folders-boxprivate) and install the packages in the box, which then has its
own copy. With [mount protection](secrets.md#how-hiding-works), a launch stops when the folders and
files to cover are more than 1,000.

An unreadable folder that Git does not ignore stops the launch, because it can hold project files.
So does an unreadable folder with agent settings, such as `.claude` or `.codex`. The settings can name
programs that a box must not change, and co:op cannot read which.
In a [fork](forks.md), any unreadable folder stops the review of the fork's commits. Its box can
close a folder and so hide which programs the commits change. Remove the folder from the fork or make
it readable for your user.

## Local editor settings

In a Git checkout, co:op hides ignored dotfiles and ignored files inside dot folders.
For example, if you track `.vscode/settings.json` and ignore `.vscode/tasks.json`,
the box can edit the settings and switch between versions in Git. Your local tasks
stay private. **Your editor can load tracked edits before you review them.** Check
`git diff` and `git diff --cached` before reloading a project you trust.

To share one existing file, run this in a terminal on your computer from the checkout.

```bash
coop approve --share-file .vscode/tasks.json
```

For a tracked file that a built-in secret name hides, the same command
[approves one version of it](secrets.md#show-one-tracked-file) instead.

This lets new boxes and project services read and change that file, including future
versions at the same path. It leaves siblings alone. New forks inherit the choice at
creation. To remove it, run `coop approve --unshare-file .vscode/tasks.json` in the
checkout where you want to stop sharing. Restart running boxes and services to pick
up the change. When a new box joins a Docker session, co:op checks whether
its services still have the right file access. If that changed, co:op follows
the normal service startup path. It may wait for other boxes to finish. Ordinary
source edits keep the services running. Git, Claude, Codex, secret and `.coopignore`
protections still apply.

The box uses the index and ignore rules from launch, including nested `.gitignore`
files and exceptions. [Kernel protection](secrets.md#how-hiding-works) also refuses
new matching paths, even when absent at startup. It can report a permission error
when saving one. In a private checkout, mount-only protection lets a tool
create a matching name in its own working folder. The file stays there, even
if the name did not exist at launch. An additional shared bind mount can only
cover existing paths. Run `coop doctor` to see which protection you have.
Use a new box after changing ignore rules or
switching to a branch that starts tracking a previously private file.

Ordinary ignored build folders, including `node_modules/.bin`, stay usable. The
task queue, app context and attachments retain their dedicated access rules.

## Your checkout and Git

Agents, presets, editor sessions, `coop shell` and `coop run` use a private
working folder for your project or fork. Ordinary source saves travel between
the two working folders. In a Git repository you can add a remote, set an
upstream or use sparse checkout. Files outside the sparse selection stay on
your computer. A new nested repository or linked worktree stays in the private
checkout. A folder without Git also supports ordinary saves.

In an ACP editor session, you can stage a draft and keep editing it with
the agent. Each save appears in the project folder while your staged copy
stays intact. Use `git diff` to see the edits since staging. If you and the
agent edit different parts of a text file at the same time, co:op combines the
edits in both folders when it can verify the shared version and merge them
cleanly. If the edits conflict or co:op can't verify that version, it keeps
both copies. An agent commit of a file you staged or edited reaches your branch
once both sides hold the same file. Your staged copy is kept as it was, so
`git diff --cached` then shows the session's lines as removed until you stage
the file again. Do that before you commit it yourself.

When the command ends, co:op checks the branch, staged files and working files
before bringing your changes back. If the update includes startup settings,
review it in `coop approve`. The host keeps its own Git configuration.

Ordinary edits, including binary files, can be up to 128 MiB each. When
bringing back Git changes, co:op compares up to 128 MiB of content in total,
including old and new versions. Files that need startup approval, including
scripts named by settings, must fit in a 1 MiB review per file. If a change
is too large to check, co:op keeps the private checkout for recovery.

On Apple Container, even an edit in place on your Mac arrives as a
complete replacement in the private checkout. If the box still sees the
old path and cannot open the file for reading, it retries once with a
fresh path lookup and permission check. If your development server relies
on file change notifications, enable polling so it notices replacements.

A paused merge or rebase stays in the private checkout. Use the key co:op
prints in the same project to finish it. For example, to continue a rebase
after resolving conflicts, run `coop run --resume-checkout <key> -- git rebase --continue`.
If co:op stopped before printing the key, use `coop shell --list-checkouts`
in the same project or fork. The list shows available keys, newest first.

When file sharing changes while a session's commits conflict with your
project, co:op saves them in your project's Git without the files you no
longer share. The list then also shows the commands that read and apply them.

co:op also tries to publish what a stopped session left. It does so when an
editor session starts in the project, after each update an editor session
publishes, after a terminal session ends and before `coop loop` starts. The
session's finished tasks then close too. A change that conflicts with the
project or needs your approval keeps waiting, and so does work for a task that
you freed or that someone else took. `coop shell --publish-checkout <key>`
tries one checkout now and prints why it still waits.

After recovering your work, run `coop shell --discard-checkout <key>`
to delete that saved checkout. Confirm only if you can lose its unpublished
files, commits and stashes, and the commits it saved in your project's Git.
co:op keeps active checkouts and asks you to resume one first if its
previous runtime might still be using it.

New editor sessions leave wholly Git-ignored build folders named
`target`, `build`, `_build`, `dist`, `coverage` and `.next` on the host.
Tracked files and explicitly shared inputs stay available.

On Docker Desktop for Mac, Git can pause a rebase because it sees a file
as changed just after replacing it. Open `coop shell --resume-checkout <key>`
and check `git status` and `git diff`. If the tree is clean and Git says
the rebase is still in progress, review the remaining steps before
running `git rebase --continue`. Keep any edits you find.

After a fresh shell, command or editor session ends successfully, co:op can remove
its private copy if it verifies that nothing changed, including ignored files and Git
data. If that check exceeds 512 MiB, 100,000 entries or 128 directory
levels, co:op keeps the checkout. Interrupted commands keep theirs too.

Daily cleanup can remove an older saved copy after seven days if publication
finished and co:op can verify that the copy stayed unchanged. When saved
copies exceed 1 GiB in a project, cleanup can start after one day. Active
sessions, task references, private changes and uncertain copies stay.

To inspect the files or recover a stash, use `coop shell --resume-checkout <key>`.
If sharing rules have changed, start a new session. For a stopped checkout,
you can recover individual files from the listed folder. Treat them as
untrusted and avoid running Git or opening that folder as a trusted project.
To return to an agent, pass the key before its own arguments, for example
`coop claude --resume-checkout <key> --resume <session>`. The checkout key
selects the files and Git state. The provider's session ID selects the conversation.
A fresh command opens a separate checkout.

In a private checkout, `tasks_complete` saves a request. The session's
`tasks_get` and `tasks_list` show `completion_pending: true` until the host
applies the update. Only `done` confirms that the task closed. The task stays open
if you decline the changes, if someone else took the task, or if its checklist
has an open item. The open thread then says why.

If the host branch or the same files changed, co:op keeps the private copy.
When a branch change holds up task completion, the editor shows how to inspect
that copy after the session ends. Check the commits in your project before
closing the task. File edits can arrive before the commits do.

Before a build, install or editor restart, check for changes to files such as `Makefile`,
`package.json` scripts and editor settings. [`git diff`](https://git-scm.com/docs/git-diff)
shows unstaged edits to tracked files. Use `git diff --cached` for staged edits and
[`git status`](https://git-scm.com/docs/git-status) to find new files. Git normally leaves
ignored files out of that list.

`coop secrets find --include-ignored` also checks build and startup files in the ignored
paths it scans. The [loop's closing summary](loop.md#files-that-run-on-your-computer)
lists changes since launch, including individually ignored files. It skips whole ignored
folders. These lists help you review changes. They cannot stop an editor from loading a file.
For example, the [fork review](forks.md#what-stops-a-merge) can stop a merge that changes
Copilot hooks or an Antigravity plugin. In a shared checkout, those files change immediately.

Git can run programs named by local settings and hooks. A private checkout
has its own Git store. Local settings, the index, worktree registrations and
in-progress operations there are separate from their host counterparts.
An in-project link to visible settings can supply repository data. Relative
includes stay in the private copy when their targets are available there.
If you add a module or change which files are shared, start a fresh session
to pick up the new layout.

### Git metadata in shared mounts

For a shared repository under [eBPF protection](secrets.md#how-hiding-works),
the following limits apply.

| Path | In the box |
|---|---|
| `.git/config` | read-only |
| `.git/objects/info/alternates` and `.git/objects/info/http-alternates` | read-only, and cannot be created. Git can still use the shared objects and update pack lists and commit graphs |
| `.git/hooks/`, `.git/info/`, `.git/remotes/` and `.git/branches/`, with everything in them | read-only; nothing is added, removed or renamed |
| `.git/config.worktree` and `.git/commondir` | read-only, and cannot be created |
| the same paths in the Git folder of each submodule under `.git/modules/` | the same |
| `commondir` and `config.worktree` in the Git folder of each linked worktree under `.git/worktrees/` | the same |
| the `.git` folder itself | cannot be renamed or replaced |
| `gitdir`, `HEAD`, index and pending merge, rebase and sequencer files for linked worktrees outside the project | read-only, including names that do not exist yet |
| the `.git` file of a project that is a linked worktree or a submodule | read-only |
| a file in the checkout that `include.path` or an `includeIf` names, `core.attributesFile` and `core.excludesFile` | read-only, and cannot be created |
| the folder or file in the checkout that a linked `.git/hooks`, `.git/info` or `.git/config` leads to | the same as the path itself |

You can commit, merge, rebase, fetch, push, tag, stash and add worktrees in the box.
If a checkout needs to replace a protected file, check the result before you continue.
Git can update other files even when it reports an error on the protected one.

Commands that save a setting work in the box too: `git config`, `git remote add`, `git remote
set-url`, `git branch -u`, `git push -u`, `git submodule init`, and a new branch that records its
upstream. The `git` command on the box's `PATH` saves these changes in a private copy
of `.git/config`. Your host settings stay in place.

If `.git/config` is a symbolic link, its destination must be a visible regular file inside the
checkout, at most 1 MiB, with no other hard links. Relative includes still start in `.git`.
When you redirect the link, the next box starts from the new config. Saved settings from the
old link do not follow it. If the runtime cannot confirm that a box stopped, co:op waits until
a later launch confirms the folder is unused before recovering its settings.

When a box ends, co:op keeps these settings from its copy and gives them to the next box of the
same checkout:

- a remote's `url`, `pushurl`, `fetch`, `push` and `tagopt`
- a branch's `remote`, `merge` and `rebase`
- a submodule's `url` and `active`
- `user.name` and `user.email`

At interactive and loop startup, co:op asks Git in the box for the effective name and email.
It checks each separately, so a project name and global email work together. If one is missing,
the warning shows how to set it for the repository. The check runs with a co:op entrypoint or
a known image without an entrypoint. Custom commands on other images start unchanged.

Every other setting lasts only for the box that saved it. That covers every setting that names a
program, such as an alias, `core.fsmonitor`, a filter or a remote's `uploadpack`. An address that
starts with `ext::` or `-` is not kept either. The kept settings are in
`~/.local/state/coop/git-settings/`, outside the checkout, and Git on the host never reads them.
co:op keeps at most 256 settings and 64 KiB per checkout. A box that would pass either limit keeps
none of its own. When two boxes start with the same host value and change the same setting,
the one that ends last wins.

If you change a setting on the host while a box is running or after it ends, your change takes
precedence. For example, if you change a remote's URL on the host, the next box gets your URL.
The box can still save unrelated changes, such as an upstream branch. To change a setting for
the host, run the command on the host.

`git rev-parse --git-common-dir` and `git worktree list` print the project's own paths in the box,
as they do on the host.

Not restored:

- `git sparse-checkout set` is still refused in the box. It writes `.git/info/sparse-checkout` and
  `.git/config.worktree`, which the box cannot write.
- The private copy works through the `git` command on the box's `PATH`, also for the Git commands
  a hook or an alias runs. A program that runs Git by its full path, such as `/usr/bin/git`, or
  reads the repository with a Git library, sees only your `.git/config` and cannot write it.
- A project whose `.git` is a file gets no private copy.

With kernel protection, co:op follows includes from `config.worktree` in existing linked
worktrees and submodules, and from each initialized submodule's `config`. Relative includes
start beside the Git filename, even when that file is a link. co:op checks the main project
first, up to 16 settings files and four levels of includes. It scans up to 16 MiB of extra
module settings. Ordinary modules that name no other files leave the include budget intact.
Startup lists the settings co:op could not check.

For relative `core.attributesFile` and `core.excludesFile` paths in initialized
submodules and linked worktrees inside the project, co:op checks the checkout that
uses the setting. It protects untracked files and links inside that checkout when
it can verify the registration and Git history. A file in that checkout's index
or history stays editable so a branch switch can replace it. A host Git command
can read those edits before review. The check covers up to 16 additional checkouts
and 16 paths. A path outside the child checkout or one whose history could not
be verified gets no additional protection.

A private session keeps each initialized submodule's checkout and staging area separate
from the host. You can run `git submodule update --recursive` and stage changes in a
child without changing the host's copy. Resume the session to continue that work.
If a module links its settings to a file in the project, edit that file and review
the change with `coop approve`. On resume, co:op updates its private copy of those
settings unless you also edited the copy independently.

In co:op's images, `git submodule update` can advance an initialized module and its nested
modules without rewriting an already correct `core.worktree`. A real settings change still
needs a host update. A custom Git installation may try to rewrite that setting even when
it hasn't changed. In that case, run the update on the host.

The rules are set when the box starts. A submodule or a linked worktree you add on the host while a
box runs is covered from that box's next start.
When a service mounts the repository, adding a linked worktree outside the project can restart
the service on the next join. Editing a merge message in that worktree keeps the service running.
A new worktree inside the project does not trigger a restart by itself. Its `commondir` stays
writable in an older service until the service is replaced.

When you open a registered linked worktree as the project, mount protection gives the
box and services a read-only copy of its top-level `.git` file. The main checkout must
be outside the project and the file must have just one name. A hidden pointer stays hidden.
After a host repair, start a new box to pick up the updated file. The copy does not grant
access to the main checkout.

When a writable box uses mount protection and co:op's Git launcher, it reads a
snapshot of an existing `.git/config` with a single hard link. Use `git config`
in the box to change its private settings. Restart the box to pick up host
config edits. On a shared filesystem a host editor that replaces the file
while a box runs can uncover the new file in that box. Restart the box after
saving on the host.
If the file exceeds 1 MiB, only the raw copy is available. Above 16 MiB,
mount protection stops the launch.
An existing top-level `.git/hooks` directory also gets a working copy for that
box, so Git LFS can install hooks without changing the host's copies.

With mount protection, a Docker Compose service that mounts the project or
its existing `.git` directory for writing gets its own Git store. It starts with
the checkout’s branches, tags, staged files, settings, default hooks and initialized
submodules. Source files and build output stay live. Git changes in the service
stay with that container, including across a stop and restart. Save commits
you need elsewhere before removing or recreating the service. A fresh service
gets a new copy from the host. For a healthy stack with the same settings,
image IDs and Git inputs, `coop up` can reuse the running containers. Creating
a new copy takes time and disk space for the project history.

When the last container is removed, co:op checks for changes to the service’s
Git history, staging and unfinished operations. If those files changed or the
check failed, co:op keeps the private Git store and prints its location.
Treat the saved files as untrusted. New containers never load them. A change
only to the local config or default hooks ends with the container.

A service that mounts the config file itself for
writing gets a read-only snapshot. A direct writable hooks mount gets a copy.

These cases are not covered, and plain Git on the host can still run what the box wrote:

- Mount protection still leaves other Git metadata writable. The config and hook copies
  above do not cover missing paths, symbolic links, other hard links to the same files,
  other direct mounts into Git metadata or replacement of the mounted directory
  on the host. A box that starts under mount protection says so.
  [How hiding works](secrets.md#how-hiding-works) lists what selects it. A `HEALTHCHECK` in the
  project's Dockerfile, which a box can write, is not on that list.
- A new repository nested in the checkout has its own settings. Once the box adds it to the index
  as a submodule, `git status` on the host reads them. The same holds when the box rewrites the
  `.git` file in a submodule's working folder.
- Hooks selected through `core.hooksPath` that Git tracks stay writable in a box: `.githooks` from `coop init`, and the hook files
  in `.husky`. Your next commit on the host runs hooks a box may have changed, the same way your
  next `make` runs a `Makefile` it changed. See
  [Git hooks in the checkout](#git-hooks-in-the-checkout) for the hooks Git does not track.
- An included file or a link target in a fork's checkout, or one first named after the box started. A box that was running when you added the include keeps the rules it
  started with until it restarts.
- A project file included by your global or system Git configuration. co:op checks
  the [global hooks path](#git-hooks-in-the-checkout) separately. It does not protect
  every file that your personal Git configuration includes.
- An unfinished rebase the box leaves in `.git` can hold `exec` steps. `git status` says that a
  rebase is in progress; `git rebase --abort` runs none of it, `git rebase --continue` does.

co:op runs its own host Git commands with separate settings. If you use a split index,
co:op reads the index and its shared file together. A command that updates the index
can combine them into one file. Your staged changes and Git's split index preference
stay in place.

### What changed in Git while a box ran

A box can move a tag, delete a branch, drop a stash or leave a rebase unfinished, and `git diff`
shows none of that. These changes can stay in the private checkout. After each task attempt,
`coop loop` compares the Git state with what it recorded at the start and lists the differences.

```text
Git state changed while this box ran
  refs/heads/topic · gone, was 4f0c1d2, old commit exists
    git update-ref refs/heads/topic 4f0c1d29a7e35b8c6d1f0a2b3c4d5e6f7a8b9c0d
  refs/tags/v1.2.0 · moved from 91ab3c0 to 7de2f15, old commit exists
    git update-ref refs/tags/v1.2.0 91ab3c0e5d4f3a2b1c0d9e8f7a6b5c4d3e2f1a0b
  stash@{0} · dropped, was c3d9e81, old commit exists
    git stash store c3d9e81f2a4b6c8d0e1f3a5b7c9d1e3f5a7b9c1d
  2 remote-tracking refs · gone or rewritten
  libs/parser/.git · changed · was: gitdir: ../../.git/modules/libs/parser
  rebase · git rebase --continue runs 2 exec lines · first: exec make install
    git rebase --abort
```

A command that puts the earlier state back is on its own line under the row. Run it only in
[the checkout that ran the task](loop.md#git-state-a-task-changed). Names and rebase lines
in a row are text the box may have written, so only that line is a command.

| Row | Listed when |
| --- | --- |
| `refs/replace/` | A new or changed replacement can make Git on your computer read different content for the same object ID. co:op ignores replacements in its own Git commands. |
| a tag or another ref | It existed at the start and is gone or points elsewhere. |
| a branch | It is gone, or its earlier tip is no longer in its history, as after an amend or a reset. New commits on a branch are not listed. |
| `HEAD` | It was detached at the start and its commit is no longer in the history of what is checked out. |
| `stash@{n}` | A stash entry from the start is gone. `n` is its number at the start. |
| remote-tracking refs | Some are gone or rewritten, as after `git fetch --prune` or a force-push upstream. They are one count with no command: the next fetch sets them. |
| `<path>/.git` | A submodule's `.git` was replaced or names another folder. |
| `.git/modules/<name>` | A Git folder is new there. |
| `rebase`, `am`, `merge`, `cherry-pick`, `revert` | The operation is unfinished and was not there at the start, or its state changed. A rebase whose list holds `exec` lines says how many `git rebase --continue` would run, shows the first and has `git rebase --abort` under it. |

Other new refs are omitted. Remote-tracking refs that only moved forward, as a fetch moves
them, are a count in a list that has other ref rows, and no list by themselves. After 20 rows of a
kind the rest are a count. The owner of the change can be the box, another session or you: the
list says what changed in that time, and not who changed it.

`coop run`, `coop shell` and terminal agent sessions print each change on stderr after
`Private checkout ·`, without the recovery commands. If an editor session keeps a private
checkout, use `coop shell --resume-checkout <key>` to inspect it.

A box that cannot write the checkout has no list, and neither has a project whose `.git` is not a
folder. Submodule paths are compared when the project has a `.gitmodules` file or a `.git/modules`
folder at the start. Git gets 3 seconds for the reads at the start and 3 at the end. When it
takes longer there is no list, and the box starts and ends as usual.

For Git storage that is independent of your checkout, with committed changes checked before they
enter it, use [`coop fork <name> <target> --isolated`](forks.md#isolated-write-forks).

What co:op's Git commands do depends on where the repository keeps its Git data:

| Repository | co:op's Git commands |
|---|---|
| `.git` is a pointer to another repository | don't follow it, because the agent can write one |
| a linked worktree or a submodule | follow the pointers Git creates, which co:op can check from both ends |
| a shared clone (`git clone --shared` or `--reference`) | keep working. Its `objects/info/alternates` file lets Git read another repository's objects, but only objects whose hash is already known. |
| the Git folder is elsewhere (`git init --separate-git-dir`) | refuse to run |
| `objects`, `refs` or `packed-refs` link to another place | refuse to run |

co:op runs these checks before each of its Git commands, so an agent that is still running can
change a pointer between two commands.

### Settings files in the checkout

A settings file that `.git/config` includes from the checkout, such as `../.gitconfig`, can name
any program Git runs, so the box cannot write it. The same holds for the files
`core.attributesFile` and `core.excludesFile` name, and for the folder or file a `.git/hooks`,
`.git/info` or `.git/config` that is a link leads to. These rules apply in a checkout that is not a
fork.

This includes individual [Git hooks](https://git-scm.com/docs/githooks) linked from a
regular hooks directory and linked `info/attributes`, `info/exclude`, `info/grafts` and
`info/sparse-checkout` files. co:op checks these links in existing submodule Git folders
too. It checks linked `config.worktree` files there and in linked worktrees. Use
`coop approve` to review changes to their destinations in the checkout. A link from
a sample hook or a README in an ordinary Git hooks folder leaves the destination editable.

co:op reads the names when the box starts, from `.git/config`, `.git/config.worktree` and each file
they include that is in the checkout, at most 4 includes deep and 16 files. Every `includeIf` counts. It protects
only what those settings name: a `.gitconfig` that nothing includes stays ordinary source.

Settings that co:op cannot read protect what it read before them. The launch prints the part:

```text
Git settings not read, what they name stays writable: tools/shared.config is not a settings file Git can list
```

Git in the box reads these files as before. An agent changes one through
[the proposal folder](#changing-one-of-these-files-from-a-box), like a Claude Code file.

When Git tracks such a file, the box can no longer check out, merge or rebase across a commit that
changes it. Git cannot replace the file and says `unable to unlink old '.gitconfig': Permission
denied`. `git checkout` still moves to the other branch, and the file then shows as modified.
`git checkout -f <branch>` or `git reset --hard` puts the tree back.

### Git hooks in the checkout

Git on the host runs the hooks in the folder `core.hooksPath` names. What a box may do there
depends on whether Git tracks the folder:

| Hooks folder | In the box |
|---|---|
| Git tracks a file there now or in local history, such as `.githooks` from `coop init` | ordinary source the box can edit |
| The folder is absent from the index and local history, such as Husky's `.husky/_` | the box gets its own copy; your folder does not change |

Husky writes `.husky/_` again on every `npm install` and tells Git to ignore it, so a change there
shows in no diff. A box therefore starts with a copy of the folder as it is on your computer,
mounted over it at the same path. `npm install`, commits, checkouts, merges and rebases work in the
box as before, and Git in the box runs the hooks in the copy. The copy is removed when the box
ends. Your own `npm install` on the host writes your folder as before.

co:op checks the hooks folder from Git's local or global settings and up to 16 folders named
in the project's Git settings, including worktree settings and files included from this checkout.
When the project's hooks path points into a registered worktree or initialized submodule,
co:op checks that checkout's index and history too. This keeps edits to tracked hooks
out of a temporary copy. co:op also checks up to 16 linked worktrees before copying
a folder that could contain one. A hooks path configured only in a submodule is
outside this check.

co:op also checks `.husky/_` when the checkout has a `.husky` folder. In a fresh clone
Husky has not set `core.hooksPath` yet, so co:op makes an empty `.husky/_` when the box starts.
Git does not list an empty folder.

Under [eBPF protection](secrets.md#how-hiding-works) the box cannot write your folder under another
spelling of its name, and cannot rename a folder above it.

In the box these commands fail for a folder that has a copy:

| Command | Result |
|---|---|
| `rm -rf .husky/_` | empties the copy, then fails with `Device or resource busy` |
| `git clean -fdx` | removes everything else and the files in the copy, prints `failed to remove .husky/_/`, exits 1 |
| `mv .husky elsewhere`, `git mv .husky elsewhere` | `Permission denied` under eBPF protection |

`git clean -fdx` already ends this way in a box that hides an ignored file such as `.env`.

Not covered:

- Under mount protection the copy keeps ordinary work away from your folder, and a box can still
  reach it: it can rename `.husky` and make a new one, or use another spelling on a disk that
  ignores letter case.
- A hooks folder that does not exist when the box starts, other than `.husky/_`. A box can make it,
  and your next commit runs what is in it.
- A folder that another local branch tracks stays shared so switching branches can update the
  host checkout. If Git cannot check the history, co:op reports that the folder stays shared.
  Restart the box before checking out newly fetched history that starts tracking a copied folder.
  Otherwise the files Git writes there land in the temporary copy.
- What a generated hook runs in turn. Husky's hooks run the tracked file of the same name in
  `.husky`, and that file runs your scripts.
- A fork's checkout, or files hidden as secrets. The copy omits those files.
- A box that was running when you first ran `npm install` on the host keeps the rules it started
  with.

## Files Claude Code runs on the host

Claude Code can run hooks when you open the project on your computer or
change folders with `/cd`. Codex also reads settings in folders between the
project root and its working folder.

In a private session, edit and test these settings normally, including in
subfolders. You can switch branches, remove a generated folder or add a
configuration. The original settings and the scripts they already run stay
in place on your computer until you review the update in `coop approve`.
That includes a change to the script alone. If someone changes it during
review, check the new contents before approving again. Ordinary skill and
role files sync like source files unless a startup command uses them or
another rule makes them private.

For a shared host checkout under [eBPF protection](secrets.md#how-hiding-works),
the following table describes the restrictions at the project root.

| Path | In the box |
|---|---|
| `.claude/settings.json` and `.claude/settings.local.json` | read-only, and cannot be created |
| `.claude/hooks/`, with everything in it | read-only; nothing is added, removed or renamed. It cannot be created |
| each script in the project that a command in those two settings files names | read-only, and cannot be created when it does not exist |
| `.mcp.json` in the project's top folder | read-only, and cannot be created |
| each program or script in the project that a server in `.mcp.json` runs | read-only, and cannot be created when it does not exist |
| the `.claude` folder itself | cannot be renamed or replaced. When it does not exist the box can make it, as a folder only, and remove it while it is empty |

The rest of `.claude` stays writable: `.claude/worktrees`, `.claude/skills`, `.claude/agents` and
`.claude/commands`. A write to a protected file fails with `Permission denied`.

A script that a hook names is read-only wherever it is in the project: with
`"command": "bash tools/check.sh"` in the settings, the box cannot edit `tools/check.sh`. The files
beside it stay writable.

co:op finds the scripts when the box starts. It reads the `command` of each hook, and
`apiKeyHelper`, `awsAuthRefresh`, `awsCredentialExport` and `otelHeadersHelper`. In `.mcp.json` it
reads each server's `command` with its `args` as one command. In each command it
reads every part between `&&`, `||`, `;`, `|` and line breaks, and takes the paths in the project
that the part runs:

| Command | Read-only script |
|---|---|
| `.claude/hooks/gate.sh`, `./tools/check.sh --fast`, `"$CLAUDE_PROJECT_DIR"/tools/check.sh` | the first word |
| `bash tools/check.sh`, `python3 -u tools/check.py`, `bash -c 'tools/check.sh'` | the script after an interpreter and its options |
| `node --require ./a.js tools/b.js` | `a.js` and `tools/b.js` |
| `cd tools && ./check.sh` | `tools/check.sh` |
| `CI=1 exec ./tools/check.sh`, `env A=b ./tools/check.sh`, `source tools/env.sh` | the script after the variables and the wrapper word |
| `npx tsx tools/check.ts`, `uv run tools/check.py` | the script a runner starts |

When a protected name is a link to a file or folder in the project, the link and what it leads to
are both read-only. A script that does not exist yet cannot be made by the box. When its folder is
missing too, the box can make the folders and not the script.

A command co:op cannot read to the end, such as one with `eval`, `xargs`, a variable in a path or
more than 4096 characters, protects the scripts read so far. The launch prints the command:

```text
Claude settings command not read, its scripts stay writable: eval "$HOOK"
```

A command that runs a tool by name through `npx`, `bunx` or `pnpx`, or a package script through
`bun run` or `uv run`, is printed only when it may run a file of the project:

| Command | At the launch |
|---|---|
| `npx some-server`, `npx prettier --check .`, `bun run lint`, `uv run pytest` | nothing is printed: the command names no file in the project |
| `npx zx ./script.mjs`, `npx nodemon server.js`, `npx vite-node tools/x.ts` | printed: a word is spelled like a file. The file stays writable |
| `uv run -m pkg.mod` | printed: it runs a module of the project |
| `bun run index`, `npx some-tool notes` | printed when the project has `index.ts` or a file `notes`, and not otherwise |
| `npx tsx tools/check.ts` | printed, and `tools/check.ts` is read-only |

### Desktop context in an open box

The desktop refreshes the project summary and conversation copies in `.agent/tmp/app/`
between messages. Under kernel protection a box can read each update as it arrives.
The desktop project agent also gets a live read-only copy under mount protection.
The app writes it from saved conversations and current status. Closing the box removes
the private copy. Existing hidden paths and private folders take precedence.
Other boxes using mount protection can still edit the checkout's copy. Ordinary scratch
files next to the summary stay writable. Treat the text as context, never as permission
to perform an action.

### Files Codex runs on the host

Codex reads a project's own settings once you trusted the project, which it asks one time. From then
on it runs the hooks they name and starts their MCP servers when you open a session in the checkout
on the host. In a private session, review changes with `coop approve` as
described above. The following table applies to shared host checkouts under
kernel protection.

| Path | In the box |
|---|---|
| `.codex/config.toml` and `.codex/hooks.json` | read-only, and cannot be created |
| `.codex/hooks/` and `.codex/rules/`, with everything in them | read-only; nothing is added, removed or renamed. They cannot be created |
| each script in the project that a hook, an MCP server or `notify` in those two files names | read-only, and cannot be created when it does not exist |
| the `.codex` folder itself | cannot be renamed or replaced. When it does not exist the box can make it, as a folder only |

The other project files stay writable, including `.codex/agents` and `.codex/skills` (even when
it links to `.agent/skills`).

A provider's [personal roles and skills](agents.md#personal-roles-and-skills) start from the versions you accepted
for this project. Changes made inside the box wait for review after the box exits.

In the box's home, Codex gets a fresh, writable `~/.codex/shell_snapshots` folder each time
a box starts. It can save and reuse shell state while that box runs. Reopening a conversation
in a new box keeps the conversation and starts with fresh shell state. co:op leaves snapshots
from earlier versions on disk and hides them from the new box. If a file or symbolic link
occupies that folder's place, co:op asks you to move it aside before starting Codex.

Each box also starts with a fresh Codex model cache. Codex can save models for that run.
A new box can use the models bundled with Codex offline and refresh the list when connected.
The list in `coop models` keeps its own cache on your computer.

`.codex/rules/` holds the `*.rules` files that let Codex run a command without asking you.
`.codex/hooks/` is where a project keeps its hook scripts. Codex runs a file from it only when a
hook names the file.

co:op reads the commands as it reads Claude Code's:

| In `config.toml` or `hooks.json` | Read-only file |
|---|---|
| the `command` of each hook | the scripts the command runs |
| `command` and `args` of a server under `[mcp_servers]` | the program or script, found from the server's `cwd` when it has one |
| `http_headers_helper` of a server reached by URL | the scripts the helper's command runs |
| `js_repl_node_path` | the file, found from the `.codex` folder |
| `notify` | the program or script |

A command it cannot read to the end protects the scripts read so far, and the launch prints it:

```text
Codex settings command not read, its scripts stay writable: eval "$HOOK"
```

A `config.toml` that co:op cannot parse as TOML is read-only all the same, and the launch says once
that the commands in it are not known:

```text
Codex settings command not read, its scripts stay writable: .codex/config.toml could not be parsed, so the commands in it are not known
```

### Changing one of these files from a box

Each box has a folder at `/coop/host-files/` with a copy of every protected file at the same path,
such as `/coop/host-files/.claude/settings.json`. The agent changes the copy, adds a new hook under
`/coop/host-files/.claude/hooks/`, or removes a copy to remove the file. The Codex files are there
under `/coop/host-files/.codex/`, and the
[Git settings files in the checkout](#settings-files-in-the-checkout) are there too. A change to
one of those needs a fresh proposal if the path, its purpose or the set of Git worktrees and
modules that use it changes. For example, a second module can start using the same hook.
If an older draft lacks this information, co:op keeps it and asks for a new proposal from a
fresh box. Other files can still be approved. The proposed path must match the spelling on disk. Nothing changes in the
checkout until you answer the review, in the desktop app or with `coop approve` on the host. In a
terminal it reads:

```text
Files that run on this computer
  modify  .claude/settings.json
    runs      Claude Code runs its hooks when a session starts or uses a tool in this project.
    from      claude box 9bd0430a27d4f3e9, started 2026-12-22 10:04
    sha256    13841f3b5f2f -> a97505fea589
    mode      0644
      - {}
      + {"hooks":{"Stop":[{"hooks":[{"type":"command","command":"make check"}]}]}}

Apply these file changes to this project? [y/N]
```

The review is in the desktop app and in `coop approve`. The app lists the changes in its approval
panel under "Files that run on this computer", with their own two buttons. This question is separate
from the one about network access. A yes writes exactly the files shown. A no leaves the checkout as it is and is not asked again until
the proposal changes.

Reopen the review if you switch branches, change sparse checkout or replacement refs,
or stage a different version of a reviewed file or a program it names. This includes
staging an empty file you previously marked with `git add -N`. Unrelated edits and
staging can continue.

If a merge, rebase, cherry-pick, revert or bisect starts or ends, review the change
again. You can approve a file while resolving a conflict. During a Git operation the
review also checks the current commit. Outside an operation, an unrelated commit
on the same branch leaves the review valid. If Git is writing the index, let it
finish and reopen the review.

If a box writes a proposal under `/coop/host-files/`, apply the change in the app
or with `coop approve`, then commit the file on the host.

When the review shows a **session update**, approval applies the working files,
staging and commits together in this checkout. Check the branch, the settings
and the programs they run. Declining keeps the private copy. A **task update**
waits for the loop to resume after you approve it.

The review shows every line that changes, with three unchanged lines around each place. co:op lists
a change with the reason and leaves it out of the yes when it cannot show it whole or cannot apply
it:

| Row | When |
|---|---|
| `refused` | the proposed file is a link, is not a regular file, is larger than 1 MiB, is not text, has more than 1000 lines or a changed line longer than 4096 bytes, is a file hidden from boxes, or holds a character a line cannot show as it is, such as one that reverses the direction of the text or draws as nothing |
| `conflict` | the file changed in the checkout after the box started, two proposals hold different versions of it (also under names that differ only in upper and lower case), or `.claude` is a link on the host, which co:op does not write through |

The other files of the review are still applied. A refused or conflicting change is shown once, with
the folder that holds the proposal. Files in the folder that are not protected are ignored.

Before applying a group of files, co:op saves their current versions. It checks the whole group
again before reporting success. If a write or check fails, it tries to put back the files it
changed. A later edit or deletion stays in place. The result lists each file as `restored`,
`unchanged` or `not restored` and gives the path to any previous version it had to keep.

If co:op quits partway through, some files may already be in place. Open the review again
in the app or run `coop approve`. Approving again skips files that already match. The
interrupted review keeps its copies under `~/.local/state/coop/host-files/` in a
`review-*` folder. Its `manifest.json` lists the project paths and their saved copies.

A copy the box has not changed follows the file in the checkout: when you edit
`.claude/settings.json` on the host while a box runs, the box's copy is replaced the next time
`coop approve` or a launch reads the proposals.

To discard a proposal, answer no. A running box keeps its copy, and the agent can propose again.
When the box has ended, co:op moves the proposal to a `kept` folder in its own state, prints the
path, and removes it 30 days later:

```text
Files not applied.
  kept  /Users/you/.local/state/coop/host-files/5f0c.../kept/9bd0430a27d4f3e9-20261222T101502/files
```

A `names` row identifies a script that was writable when the box started. For local programs
named directly by Claude, Codex or MCP settings, co:op checks the contents, permissions and
link destinations again when you approve. A changed program needs a fresh review. If a box or
service can still edit it, the setting and any related proposals stay pending. You can apply
unrelated files now and run `coop approve` again after that work finishes. A `not read` row
identifies a command co:op could not fully resolve. Review that command yourself.

In a terminal each long line of a change is cut at the terminal's width, and every piece starts
with the line's own `+` or `-`. A character a line cannot show as it is, in a file already in the
checkout, is printed as its code, such as `\u202E`.

### What this does not cover

- A fork's checkout. Read a fork's changes to these files in its diff before you merge it.
- Mount protection. There the box can write all of these paths.
- Files a protected script runs in turn. `tools/check.sh` is read-only when a hook names it; a
  `Makefile` that it calls is ordinary source the box can change, like every file you build or run.
  The same one level holds for `.mcp.json`: the program or script a server runs is read-only, and
  what that script runs is not.
- A command that runs a tool by name through `npx`, `bunx` or `pnpx`, or a package script through
  `bun run` or `uv run`. The tool comes from a package fetched on the spot or from a folder in the
  project that the box can write, such as `node_modules/.bin`, so co:op cannot name the file. The
  launch prints the command only when it may run a file of the project.
- A command co:op cannot read to the end, a program on `PATH` and a path outside the project. A
  settings file larger than 1 MiB is not read for commands. The hooks folder and the settings
  files are protected all the same.
- In an additional shared mount, the root-only file protections do not cover
  settings in subfolders. Review the folder before starting a host agent there.
- The settings of Claude Code and Codex in your home folder, which a box never sees.
- The `env` of a server and `shell_environment_policy` in `.codex/config.toml`: a `PATH` or
  `NODE_OPTIONS` value there can lead to a file in the project, which stays writable. The file
  itself is read-only all the same.
- A link that leads out of the project: the link is read-only and its target is outside the box.
  When `.claude` itself is a link, each proposed change is listed as a conflict that says so, and
  you copy the change from the proposal folder by hand.
- A kept service started before the settings named a new script. co:op starts it again at the
  next launch.

In the box, Git cannot rewrite a protected file that is tracked. `git checkout <branch>` across a
commit that changes `.claude/settings.json` prints `unable to unlink old '.claude/settings.json':
Permission denied`, switches the branch and leaves the file as it was, so `git status` shows it as
modified. `git checkout -f <first branch>` prints the same error and leaves a clean tree. Make such
a switch, merge or rebase on the host.

## Toolchain: .tool-versions

The default box has no Go, Terraform, Elixir or Rust, so an agent can't build or test a project
that needs one of them. Pin the versions in an asdf `.tool-versions` file, then build them into
the project's image. For a Go project:

```bash
printf '\n%s\n' "golang 1.26.5" >> .tool-versions
coop init --stack asdf
coop build
```

`coop init --stack asdf` writes an `.agent/Dockerfile` that installs the pinned versions, unless
the file exists. Plain `coop init` does the same in a repo that has a `.tool-versions`. The box
installs only the `.tool-versions` at the repository root. When a file below it, such as
`backend/.tool-versions`, names other versions, `coop init` lists them: add them to the root file,
where one line can hold several versions (`golang 1.26.5 1.25.1`). When a tool has several lines,
the box installs the versions on all of them, while asdf on your computer reads only the first line.
`coop init` lists the versions on later lines: remove the ones you do not use. The build stops at a
tool with more than 100 versions, or a file with more than 100 tools.

Beside it, `coop init` writes `.agent/Dockerfile.dockerignore`, which limits the build to
`.tool-versions`, the one file that Dockerfile copies. An edit to any other file, such as a test,
asks for no new build. When you add a `COPY` to the Dockerfile, add a `!path` line for that file.
`coop init` leaves an ignore file that exists as it is, and writes none beside a Dockerfile you
wrote or changed.

`coop init` prints the commands for each language it finds unpinned, such as Go from a `go.mod`,
unless you wrote the `.agent/Dockerfile` yourself. For a line that installs nothing in the box, such
as `golang system`, it names the line to change. Until the box has Go, Terraform, Elixir or Rust,
the commit check skips that language's format check and prints a warning.

The box installs nothing from `mise.toml`, `.nvmrc` or `.node-version`, and it has npm but no pnpm,
Yarn, Bun or corepack. `coop init` reads those files, mise's `config.toml` and `conf.d` in `mise/`, `.mise/`
or `.config/mise/`, and the `packageManager` in `package.json`, and offers the exact versions they
name as `.tool-versions` lines. A Node.js version is offered when the box's Node.js is of another
major version. `coop init` also lists each folder whose own `.nvmrc` or `.node-version` names a Node.js
the box does not run there.

With open networking, a repo with a `.tool-versions` and no `.agent/Dockerfile` needs no other
setup. A run builds the tools into an image for the project when that image is missing:

```bash
cd ~/code/phoenix-app       # has a .tool-versions
coop claude --egress open   # builds the tools, then starts Claude
```

Filtered and offline runs never build that image:

- A filtered run, the default, uses co:op's client image, which has the agent CLIs but not your
  tools.
- An offline run uses the image once `coop build --egress open` has built it.

The image is co:op's box plus the versions the file lists, installed with asdf. Every box of the
project uses it, and no box can change it. The first build of a new toolchain can be slow (Erlang
compiles, for example). Later runs reuse the image, and projects that pin the same versions share
it. Changing `.tool-versions` builds a new image on the next open run. A fork runs with its
project's tools, so a pin that a fork changes takes effect after the fork merges.

## Your own image: .agent/Dockerfile

A repository with an `.agent/Dockerfile` gets its own image, and every `coop`, `coop loop`,
`coop fork` and `coop acp` run in that repo uses it.

```bash
coop init --stack asdf  # an .agent/Dockerfile from .tool-versions
coop build              # the image for the project's network mode
```

The generated Dockerfile installs the exact versions in `.tool-versions`, so keep the versions
there and don't repeat them in the Dockerfile. It leaves out a `system` or `path:` version, which
names a tool on your computer: with `python system`, the box runs its own Python. mise's names `go`
and `node` work too. `latest` installs the newest release at the time of the build, and `latest:3.12`
the newest 3.12. mise also takes `python 3.12`, but the box build does not, so `coop init` names such
a line. A later build can reuse that layer: name a version to choose when to update. For a
different setup, write an `.agent/Dockerfile` that meets [the box contract](#the-box-contract).

When the box needs a new system package, add it to the Dockerfile's `apt-get install` step. The
generated file has that step, or a comment that marks where it goes. For a `.tool-versions` that lists
`terraform`, the generated step with `postgresql-client` added:

```dockerfile
USER root
RUN apt-get update \
 && apt-get install -y --no-install-recommends \
      gnupg postgresql-client \
 && apt-get clean && rm -rf /var/lib/apt/lists/*
USER node
```

After you change `.agent/Dockerfile` or `.tool-versions`, run `coop build`. A tool added to
`.tool-versions` later, such as PHP, can need packages the generated file lacks. While you have not
edited that file, `coop init` names those tools and the commands that write it again.

co:op keeps an `.agent/Dockerfile` that exists, so a newer co:op's fixes to how a tool installs
don't reach it. When co:op 10.1.2 to 20.1.0 wrote the file and nobody edited it, `coop init` in a
terminal offers to write it again, and `coop doctor` names it. To get the fixes in a file with your
own changes, save the file outside the project before you generate a new one.

```bash
saved=$(mktemp -d) &&
  mv .agent/Dockerfile "$saved/Dockerfile" &&
  coop init --stack asdf &&
  diff -u "$saved/Dockerfile" .agent/Dockerfile
```

Bring your edits from `"$saved/Dockerfile"` into the new file, then run
`coop build`. If setup fails, your original file is still in `"$saved"`.

### Check the tools in the box

`coop init --check-tools` runs the version command of each language co:op detects in the project,
such as `go version`, `node --version` and `cargo --version`. For a Maven or Gradle build without
its wrapper, co:op also checks `mvn --version` or `gradle --version`. They run in one box of the project
with no network access, on the image the project's agents run. When the project's network access
is filtered, that is the image a filtered run starts, behind the same gateway with nothing allowed:
no rule, no agent account, and none of the project's `box.ssh`, `box.secrets` or `uses:`. Otherwise
the box starts as `coop run --egress offline` starts it. The check runs nothing from the repository,
builds no image, sets nothing up and installs nothing.

```bash
coop init --check-tools         # one row per tool
coop init --check-tools --json  # the same result as JSON
```

Each tool gets one of four states:

| State | Meaning |
| --- | --- |
| `found` | The command ran. The row shows the first line it printed. |
| `missing` | The command is not in the box. The row lists the commands that add it. |
| `failed` | The command is in the box, and it exited with an error or gave no answer in 10 seconds. |
| `unchecked` | co:op could not run the check or verify that its results still apply. If the image or project requirements changed, check again. The row gives the reason and any suggested command, such as `coop build` for an image that is not built, or `coop net setup` for a host not set up for filtered runs. |

The command exits 0 when every tool is found and 1 otherwise. Run it again after a build. In a
filtered project, a filtered box that cannot start with nothing allowed leaves every row
`unchecked`; the check never uses the open image instead.

co:op saves the last result outside the repository. `coop init --plan --json` shows it as
`tool_check` while the image, `.tool-versions`, the box Dockerfile and the detected languages are
the ones that were checked.

The Dockerfile must be a regular file inside the repo, not a symlink. The same applies to the
ignore files a build reads: `.dockerignore` and the Dockerfile's own, such as
`.agent/Dockerfile.dockerignore`.

To build the box from another Dockerfile in the repo, or to take project services from your own
`docker-compose.yml`, set the paths, relative to the repository, in `.agent/project.yaml`:

```yaml
box:
  dockerfile: docker/agent.Dockerfile
  compose: docker-compose.yml
```

| Key | Default |
| --- | --- |
| `box.dockerfile` | `.agent/Dockerfile` |
| `box.compose` | `.agent/compose.yml` |

### Builds and network modes

A project build runs the Dockerfile with ordinary Docker networking. The restrictions on the
running box do not apply during the build, and `--egress` selects which image to build without
filtering build traffic. An agent can edit the Dockerfile and the files it copies, so a filtered
launch uses only an image built from files you approved. See [filtered networking](networking.md)
for the image checks and the limits of build protection.

With filtered networking, the default, review the Dockerfile and the files it copies, then run
`coop build` on the host. The build approves those files for this project, Docker daemon and build
settings.

```bash
coop build                    # for the project's network mode
coop build --egress filtered  # filtered, whatever the mode
coop build --egress open      # the image open and offline runs use
```

Plain `coop build` builds the filtered image unless the project or `COOP_EGRESS` sets open or
offline.

If only co:op's client image changed, or the image is missing, the next launch rebuilds the approved
files without asking. If the files changed, co:op waits for a new build:

- An interactive agent launch in a host terminal can offer `Build and continue?`, with No as the
  default. The prompt shows a saved snapshot of the build files, and only that snapshot is built,
  so review the files there.
- Commands without a terminal and unattended runs never ask. They stop and print the build command.
- `coop update` rebuilds approved files and leaves changed ones for `coop build`, because an update
  is not a review.
- An editor session connects anyway and holds your messages until the box is built. See
  [editors](integrations.md#when-the-project-box-is-not-ready).

Changing a network rule needs only `coop approve`, because co:op leaves `.agent/project.yaml` out
of every project build.

With open networking, an editor connection builds a missing project image without asking. An open
or offline run doesn't rebuild an `.agent/Dockerfile` image after the Dockerfile or
`.tool-versions` changes. The run prints a warning, and you run `coop build --egress open`. An
offline launch never runs project build instructions.

After a build, new runs use the rebuilt image. Supervised editor sessions on the replaced image
restart and reconnect. Other running boxes keep the old image until their next start. A build that
leaves the image unchanged restarts nothing.

### Box-only environment: box.env

Put non-secret defaults for the box under `box.env` in `.agent/project.yaml`, and commit them with
the project:

```yaml
box:
  env:
    PGHOST: db
    PGPORT: "5432"
```

Values are literal strings, so quote values that look like numbers. Your
`~/.config/coop/agents/env` overrides these defaults. Variables that start with `COOP_` are
reserved for co:op. A box runs in the host's timezone unless `TZ` is set here, such as `TZ: UTC`, or
in `agents/env`. co:op reads a usage limit's reset time in the same zone. A remote session takes `TZ`
from its job instead.

For an API token your app needs, use [API secrets](secrets.md#api-secrets), which keep the real
value outside the box.

### The box contract

With open or offline networking, an `.agent/Dockerfile` can start from your own base image.
A filtered run's image must be built on co:op's client image. A box image needs the following:

1. It runs as a non-root user. Claude Code refuses `--dangerously-skip-permissions` as root.
2. That user's home is `/home/node`. co:op mounts the selected provider folders from
   `~/.config/coop/agents/` at `$HOME/.claude`, `$HOME/.codex`, `$HOME/.gemini` (Antigravity's)
   and `$HOME/.grok`.
   On a different base, set `COOP_HOME_IN_BOX=/home/<user>`.
3. `claude`, `codex`, `agy` and `grok` are on `PATH` (the first two need Node), plus the ACP
   adapters if you want `coop acp`. The `agy` and `grok` binaries are their own ACP adapters.
4. It runs `git config --system --add safe.directory '*'` so Git can use the repository files
   owned by your host user. They normally appear at the repo's path on your computer. New remote
   sessions use `/workspace` inside their private boxes.

On native Linux, the user inside the image must have the same UID/GID as your host user, so it can
read a private checkout and the selected provider's files. co:op builds its managed images with
those IDs. If you supply `COOP_BASE_IMAGE` or another custom image, configure its user to match.
Managed images on Docker Desktop for macOS keep UID/GID 1000.

co:op sets the working directory, so the image needs no `WORKDIR`. This skeleton meets the
contract:

```dockerfile
FROM <your-language-base>
RUN <install your toolchain> \
 && npm install -g @anthropic-ai/claude-code@2.1.358 \
      @openai/codex@0.180.0 \
      @agentclientprotocol/claude-agent-acp@0.119.2 \
      @agentclientprotocol/codex-acp@2.18.0 \
 && url=https://storage.googleapis.com/grok-build-public-artifacts \
 && curl -fsSL "$url/cli/grok-1.0.116-linux-$(uname -m).gz" \
      | gunzip > /usr/local/bin/grok \
 && chmod 755 /usr/local/bin/grok \
 && url=https://storage.googleapis.com/antigravity-public/antigravity-cli \
 && case "$(uname -m)" in x86_64) agy=linux-x64/cli_linux_x64 ;; \
      *) agy=linux-arm/cli_linux_arm64 ;; esac \
 && curl -fsSL "$url/1.6.5-6315821237141504/$agy.tar.gz" \
      | tar -xzO antigravity > /usr/local/bin/agy \
 && chmod 755 /usr/local/bin/agy \
 && git config --system --add safe.directory '*'
ARG COOP_BOX_UID=1000
ARG COOP_BOX_GID=1000
RUN if id -u node >/dev/null 2>&1; then \
      if ! getent group "$COOP_BOX_GID" >/dev/null; then \
        groupmod -g "$COOP_BOX_GID" "$(id -gn node)"; \
      fi \
   && usermod -u "$COOP_BOX_UID" -g "$COOP_BOX_GID" node \
   && chown -R "$COOP_BOX_UID:$COOP_BOX_GID" /home/node; \
    else \
      if ! getent group "$COOP_BOX_GID" >/dev/null; then \
        groupadd -g "$COOP_BOX_GID" node; \
      fi \
   && useradd -m -u "$COOP_BOX_UID" -g "$COOP_BOX_GID" \
        -s /bin/bash node; \
    fi
USER node
```

Install Node first if your base doesn't include it. The skeleton also needs the standard
`useradd`, `usermod` and `groupmod` tools. `coop build` passes your host UID/GID as build arguments
to project Dockerfiles. When you build `COOP_BASE_IMAGE` separately, supply those arguments
yourself.

The skeleton pins the client versions checked for this co:op release. Update those versions when
you update co:op, or [inherit co:op's base](#inherit-coops-base), which supplies the clients.

Install `agy` in a folder the box user can't write, as above: Antigravity CLI replaces its own
binary in the background whenever it can. Images based on co:op also carry
`/etc/coop/antigravity-family.sh`, which co:op's `agy` launcher runs before every start. It points
`agy` at the selected account, API key or Google sign-in. An independent image must copy that file
from co:op's base image and run it with `.` before starting `agy`, or Antigravity accounts can't
sign in there.

Before starting a command, co:op's startup scripts check that Claude's selected account settings
and trust configuration are ready. Rebuild images that inherit from co:op to get this check. An
independent startup script does not provide it.

### Inherit co:op's base

Start from co:op's image to keep its client setup and add your own toolchain. `coop build`
selects the base image, builds it if needed and passes it to your Dockerfile:

```dockerfile
# coop build overrides this with the resolved base.
ARG COOP_BASE_IMAGE=coop-box
# Inherits the agent CLIs, ACP adapters, asdf, browser libraries
# and the non-root node user.
FROM ${COOP_BASE_IMAGE}
USER root
RUN <install your toolchain>
USER node
```

Open, filtered and offline runs share one base image. Changing network mode reuses it.
The first filtered run also prepares the gateway and checks filtered access.
Each box definition gets its own base-image tag, `coop-box:<definition>`, which `coop build`
prints. After an upgrade, the next launch builds the new base if needed. A plain `docker build` of
this file needs that tag passed in: `--build-arg COOP_BASE_IMAGE=coop-box:<definition>`.
`docker image ls coop-box` lists the tags.

A build also removes old images that co:op built, once no run has used them for 14 days and no
container references them:

- its definition-tagged `coop-box`, `coop-network` and `coop-toolchain` images, plus older `coop-clients` tags
- `<project>-filtered` images, when you build the project's box

A rebuild of a project's `coop-<folder>` image removes the image it replaced, when co:op built
that image and no container references it. Once a day, co:op also removes `coop-filesystem` images
under the same 14-day rule, and the records it keeps about images that no longer exist.

Every launch records the image it used, so an older co:op version you still run keeps its base.
co:op leaves alone:

- every other tag in those repositories
- a `<project>-filtered` or `coop-<folder>` image without co:op's label
- your own `COOP_BASE_IMAGE`

#### What the base contains

| Part | Value |
| --- | --- |
| Build argument | `COOP_BASE_IMAGE` |
| Distribution | Debian 13 (trixie), from `node:26.15.1-trixie-slim` |
| User | `node`, with home `/home/node` and your UID/GID on native Linux, otherwise 1000 |
| Working directory | `/workspace` |
| Runtimes | Node.js 26.15.1 and Debian's Python 3, as `python` and `python3` |
| Tool manager | asdf 0.20.3 with no tools installed, data in `/home/node/.asdf` |
| `PATH`, open and offline | `/opt/coop/bin:/home/node/.asdf/shims`, then the system folders |
| `PATH`, filtered | `/opt/coop/bin`, then the system folders |

`/opt/coop/bin` holds the agent clients. Keep that folder first. During a build the base image
uses the filtered path in every network mode. If a `RUN` step uses tools you installed with
asdf, add its shims before that step. Set the path for login shells too, since they reset it.

```dockerfile
ENV PATH="/opt/coop/bin:/home/node/.asdf/shims:${PATH}"
USER root
RUN printf 'export PATH="/opt/coop/bin:/home/node/.asdf/shims:$PATH"\n' \
      > /etc/profile.d/zz-asdf.sh
USER node
```

The base installs these Debian packages, besides the libraries that browsers need:

```text
autoconf build-essential ca-certificates curl fd-find git git-lfs inotify-tools jq
libncurses-dev libpam-modules libpam-modules-bin libpam-runtime libpam0g libssl-dev
libzstd1 locales login.defs m4 openssh-client passwd postgresql-client procps
python-is-python3 python3 python3-pip python3-venv ripgrep shellcheck socat tree unzip
util-linux zlib1g
```

### Reusing a devcontainer

If a repo already has a `.devcontainer/`, reuse its image as your base and add the agent layer on
top:

```dockerfile
# The team's source of truth for the environment.
FROM your-devcontainer-image
RUN npm install -g @anthropic-ai/claude-code@2.1.358 \
      @openai/codex@0.180.0 \
      @agentclientprotocol/claude-agent-acp@0.119.2 \
      @agentclientprotocol/codex-acp@2.18.0 \
 && url=https://storage.googleapis.com/grok-build-public-artifacts \
 && curl -fsSL "$url/cli/grok-1.0.116-linux-$(uname -m).gz" \
      | gunzip > /usr/local/bin/grok \
 && chmod 755 /usr/local/bin/grok \
 && url=https://storage.googleapis.com/antigravity-public/antigravity-cli \
 && case "$(uname -m)" in x86_64) agy=linux-x64/cli_linux_x64 ;; \
      *) agy=linux-arm/cli_linux_arm64 ;; esac \
 && curl -fsSL "$url/1.6.5-6315821237141504/$agy.tar.gz" \
      | tar -xzO antigravity > /usr/local/bin/agy \
 && chmod 755 /usr/local/bin/agy \
 && git config --system --add safe.directory '*'
USER <the devcontainer's non-root user>
# If that user's home isn't /home/node,
# run with COOP_HOME_IN_BOX=/home/<user>.
```

Reusing the image gives the agent your team's tools, and the box still limits what the agent can
read. A VS Code Dev Container normally mounts the whole workspace when you use an image or
Dockerfile, so a project `.env` can be readable there even if it is Git-ignored, unless you
[mount a narrower folder](https://code.visualstudio.com/remote/advancedcontainers/change-default-source-mount).
VS Code can also
[forward a running SSH agent](https://code.visualstudio.com/remote/advancedcontainers/sharing-git-credentials),
which lets tools in the container use a loaded key while the key file stays on your computer. With
co:op, the [SSH agent stays outside by default](secrets.md#ssh-keys-and-agent-forwarding) and
[common secret files are hidden](secrets.md).

### What Claude Code can read on your Mac

On our Mac, Claude’s Bash tool could read the README in both sandboxes. It could also read
`.env.coop-demo` in Claude’s built-in sandbox until we added a rule to block it. co:op hid the
secret file by default.

| From Claude’s Bash tool | Built-in sandbox | co:op with filtered networking |
|---|---|---|
| Read the README | 21 bytes | 21 bytes |
| Read `.env.coop-demo` | 20 bytes | Permission denied |
| Reach example.com | Blocked | Blocked |
| Connect to the Mac’s SSH agent | Operation not permitted (`EPERM`) | No SSH agent socket |

> **How we tested it**
>
> We asked Claude’s Bash tool to count the bytes in both files, connect to `example.com`, and try the socket of an empty SSH agent. Neither sandbox had a rule allowing the website. For the second file check, we added `.env.coop-demo` to Claude’s `sandbox.filesystem.denyRead` setting.
>
> Both runs used the same Mac. The [commands, versions and output](../examples/sandbox/2026-11-24-shell-checks.txt) include the settings for each sandbox. Claude’s built-in `Read` tool has [its own permissions](https://code.claude.com/docs/en/sandboxing#what-runs-outside-the-sandbox).

[Try the file check with Claude Code](https://coop.dryga.com/claude-code-sandbox.html#shadow-secret)
or [see the results for the other agents](coding-agent-sandboxes.md).

## Project services

Databases and caches run as project services, each in its own container, separate from the box.
A project has none by default. `coop init` offers the services below, or you can name them, as in
`--services postgres,redis`, and co:op writes them to `.agent/compose.yml`. In a project with
filtered networking, `coop init` also adds a network rule for each service to
`.agent/project.yaml`. Run `coop approve` once so the box can reach them.

```bash
coop init --services postgres,redis  # writes .agent/compose.yml
coop approve                         # filtered boxes may reach them
coop up                              # starts them and waits
coop claude                          # reaches db:5432 and redis:6379
coop down                            # stops them, keeps their data
coop down --delete-volumes           # also deletes their data (asks)
coop init --services                 # adds another service later
```

| Name | Image | Service and port | Connection string |
|---|---|---|---|
| `postgres` | `postgres:18` | `db:5432` | `postgres://postgres:dev-password@db:5432/app_dev` |
| `mysql` | `mysql:9` | `mysql:3306` | `mysql://root:dev-password@mysql:3306/app_dev` |
| `mariadb` | `mariadb:12` | `mariadb:3306` | `mysql://root:dev-password@mariadb:3306/app_dev` |
| `mongodb` | `mongo:9` | `mongodb:27017` | `mongodb://mongodb:27017/app_dev` |
| `redis` | `redis:8` | `redis:6379` | `redis://redis:6379` |
| `valkey` | `valkey/valkey:9` | `valkey:6379` | `redis://valkey:6379` |
| `memcached` | `memcached:1` | `memcached:11211` | `memcached:11211` |
| `rabbitmq` | `rabbitmq:4-management` | `rabbitmq:5672`, management API on 15672 | `amqp://app:dev-password@rabbitmq:5672` |
| `opensearch` | `opensearchproject/opensearch:3` | `opensearch:9200` | `http://opensearch:9200` |
| `mailpit` | `axllent/mailpit:v1` | `mailpit:1025` for SMTP, web page and API on 8025 | `smtp://mailpit:1025` |

The passwords are for development only. OpenSearch runs as one node with its security plugin off
and a 512 MB heap. Mailpit keeps every message your app sends, and agents read them through its
API. Each service except Memcached keeps its data in a named volume, and the comments at the top
of the file repeat its connection string.

`coop init --services postgres` writes this to `.agent/compose.yml`, after a few comment lines:

```yaml
services:
  db:
    image: postgres:18
    environment:
      POSTGRES_USER: postgres
      POSTGRES_PASSWORD: dev-password
      POSTGRES_DB: app_dev
    volumes: ["pgdata:/var/lib/postgresql"]
    healthcheck:
      test: ["CMD-SHELL", "pg_isready -U postgres"]
      interval: 2s
      timeout: 3s
      retries: 15
volumes:
  pgdata:
```

By default, an open or filtered box starts the project's services when it launches. An open box
starts all of them and joins their private network. A filtered box starts the services its
approved rules allow, and reaches each one only through its rule. Set the URL your app connects
with under [`box.env`](#box-only-environment-boxenv) or in `agents/env`:

```yaml
# .agent/project.yaml
box:
  env:
    DATABASE_URL: postgres://postgres:dev-password@db:5432/app_dev
```

The agent can change or delete anything in a service it can reach, so keep only development data
in these databases.

### Development and loop stacks

Which copy of the services a box uses depends on how you start it:

| Started by | Stack | Removed |
|---|---|---|
| `coop up`, or a box you launch directly with the same Compose file | the development stack, which keeps the same Compose project and data between runs | by `coop down`, which keeps the data |
| a loop run | its own Compose project, network, volumes and published ports, kept across task and provider retries | when the run ends |
| an editor session | its own Compose project, network, volumes and published ports | when the session ends. If its process is killed, the next `coop acp`, loop or `coop down` in that checkout removes them. |

Several stacks can run in one checkout without sharing service data or ports. A development
service that writes to project files works on a private copy. Ordinary edits sync both ways
within its writable mounts. An editor session's services use that session's checkout.

If a loop or `coop run` is killed while its box runs, co:op removes the box and the run's services
within seconds. An editor session's box is removed when the process that runs it dies. The next
`coop acp`, loop or `coop down` in that checkout also removes anything else left behind, such as
the services of a loop killed between tasks. Once a day, co:op does the same in every checkout,
such as a fork removed while its loop ran. That cleanup never removes the services of a session
that is still running, or a run's services while one of its containers runs.

[Apple Container](networking.md#apple-container) runs project services in their own VMs.
On Docker, services need Engine 26 or later, and filtered services need Engine 28 or later.
Docker mounts each project folder that a service binds through a volume bound to the
checkout, and checks the path every time it starts the container, so a folder replaced by a link
that leads out of the checkout fails to mount. Boxes in one checkout and `coop up` don't wait for
each other to start services: a start waits only for another start of the same stack. Where
co:op's [filesystem protection](secrets.md#filesystem-protection-contract) can't run, a service
start still waits until the other boxes in the checkout have stopped.

### Starting and stopping

When the services are ready, `coop up` lists them in the order of your Compose file, then each URL
it published with the service and container port it reaches:

```text
✓ Services ready: db, web
    http://localhost:43517 → web port 8080
```

A filtered box moves the services onto its private network, which turns those URLs off until you
run `coop up` again. If `coop up` can't read the service list from Compose, it starts nothing. If
a service exits or fails its healthcheck, `coop up` reports the service and the last lines it
printed.

`coop up` waits until every service is ready. A box launch waits up to 15 minutes, then names the
services that were not ready. An open box starts without them. A filtered box doesn't start.

To delete the services' data too:

| Command | What it does |
|---|---|
| `coop down --delete-volumes` | Lists the volumes it would delete, then asks before it permanently deletes anything. The default answer is No. |
| `coop down --delete-volumes --yes` | Deletes them without a prompt. `-y` is the short form. Without a terminal, the command deletes nothing unless you pass `--yes`. |

Neither deletes an `external: true` volume or a project file mounted from the host.

The next `coop up` or box launch applies changes to the Compose file, including stopping services
you removed. `coop down` stops those services too. co:op derives each workspace's Compose project
name from its path, so repositories in folders with the same name stay separate. If the Compose
file was deleted or no longer passes co:op's checks, `coop down` runs nothing from the file and
removes the project's containers by their Compose project label.

### Volumes from outside the project

A volume marked `external: true`, or one that sets its own `name:`, may hold another project's
data, so a service gets one only after you approve it for this repository:

```yaml
services:
  db:
    image: postgres:18
    volumes: ["shared-pgdata:/var/lib/postgresql"]
volumes:
  shared-pgdata:
    external: true
```

Run `coop up` in a terminal, or press Start services in the desktop app, which shows the same
review in its own panel. The review shows the Docker volume, which services use it and whether
they can write to it, the selected Docker daemon and, for an existing plain local volume, where it
stores the data.

- Only plain local volumes are supported. co:op refuses a volume backed by a bind mount, driver
  options or a plugin. Mount an explicit repository path instead.
- co:op creates a missing volume that sets `name:` as plain local storage only after you answer
  Yes.
- An approval does not carry over to a different daemon or a replaced volume.
- Answering No or closing the input stops the command before Compose runs.
- A box launch that starts services, a filtered box's services and `coop up` without a terminal
  refuse these volumes, even if you approved them before. A program, such as the desktop app,
  starts them only with the digest of the current review: see
  [Reviewed starts for programs](#reviewed-starts-for-programs).

Named volumes that belong only to this project need no approval.

### Secret files in services

An agent can write the Compose file, so a service that mounted `.env` would give the agent a
container that can read it. Services therefore get the same secret hiding as the box. A mount of
the repo, of one of its directories, or of a hidden file such as `.env`, `*.key` or a `.coopignore`
path does not expose the hidden contents to the service.

If a service needs a hidden file, such as a generated development TLS key for Keycloak, mount that
single file read-only with `:ro` or `read_only: true`:

```yaml
services:
  keycloak:
    image: quay.io/keycloak/keycloak
    volumes:
      - type: bind
        source: ../dev/keycloak/certs/generated/tls.key
        target: /opt/keycloak/conf/tls.key
        read_only: true
```

Compose reads a relative `source` from the Compose file's folder, so `../` leads from `.agent/` to
the repository. Then run `coop up` in a terminal, or press Start services in the desktop app, to
review and approve the file. Hidden directories
stay hidden, and so do files that a writable mount can also reach. Use named volumes for data the
service needs to change.

The approval is tied to:

- The exact Compose file you reviewed. co:op stores the approval outside the repo, so an agent
  cannot update it by editing the file. After any edit, box launches hide these files until you
  approve again.
- This checkout's private identity. Copying the Compose file or its marker does not transfer the
  approval to another checkout. An approval saved by an older co:op doesn't count until you renew
  it with `coop up`, and box launches hide these files until then.
- The exact files you reviewed. A new secret added under an approved directory mount stays
  hidden until you approve that file too.

When you approve secret files or outside volumes for a service, co:op also records the local
Docker image ID shown in the review and starts that image with pulling disabled. A tag that moves
to a different image doesn't get the same access without a review.

- Run `coop up` in a terminal to review an updated local tag. If you decline, the old approval
  stays in place and this startup stops.
- If the approved image was removed, startup stops before creating a container. Pull the tag,
  then run `coop up` to review it again.
- Before a first approval, co:op may pull an image that is not cached, using Docker's existing
  registry login. If you decline, the service gets no access: a declined volume stops startup, and
  a declined secret file stays hidden while the services start. The downloaded image stays in
  Docker's cache.

Services with no approved secret files or outside volumes keep their normal image update
behavior.

co:op gives Compose a private Docker client configuration. That configuration keeps the registry
login details, including a validated `DOCKER_AUTH_CONFIG`, but leaves out the proxy credentials in
your host configuration, so they cannot reach the services.

List the files your services need in the repo, so teammates can review the access request before
a service fails to start:

```yaml
# .agent/project.yaml — committed with the repo
services:
  require_real_files:
    - dev/keycloak/certs/generated/tls.key  # Keycloak's dev TLS key
```

The list does not grant access, because an agent can edit it. You still approve the files, on
each machine separately. The review marks listed files as expected, shows unlisted files first and
marks files added since your last approval.

A new fork gets a copy of the listed files from the parent checkout, and of the regular files in
the same folders that Compose binds, when they exist. The copy grants no service access. A listed
file must be a regular file. co:op refuses to start services while a bind source is missing, so
Compose can't create an empty directory in its place. `coop up` and a filtered box name each
service and every missing path in the repository before anything starts. Create those files or
directories on the host, then run the command again. `coop down` still works when a source is
missing.

### Reviewed starts for programs

`coop up --json` prints the questions a start would ask as JSON and starts nothing. Like a start at
a terminal, it downloads the image of a service that reads secret files or outside volumes when
the Docker daemon doesn't have it yet, to pin the image's ID. That can take minutes, and
`Downloading <image> for service <name>…` on stderr says so; stdout holds only the JSON. Its
`digest` covers everything a yes saves or a start attaches: the Compose file's bytes, the Docker
daemon, each volume's identity, the image IDs and the secret files. `coop up --digest <digest>
--yes` then starts the services with that review's answers, and only while the review still has
that digest. If the Compose file, an image or a volume changed, it starts none of the project's
services and says to review again. For a project with `uses:`, the review also binds the approved dependencies.
co:op checks that review before starting any producer. When the project has dependencies and
no Compose file, `compose` and `compose_sha256` are empty and only the dependencies start.
A dependency can change its health check path on an approved port. If it changes the port,
run `coop approve` in the project that uses it and get a fresh start review.

`coop up --serve --json` reviews a start of the dev server too, and `coop up --serve --digest
<digest> --yes` starts it, asking nothing. Add `--watch` to both. The review adds `serve`, so a
dev-server review and a plain one never share a digest: each starts only what it showed. Changing
the command, network mode or `--watch` switch requires a new review. You can still change
local preview ports and watch patterns within the same permissions. When the box starts
the services itself, in a filtered or offline project, the review covers no Compose
file. Under `--watch`, the yes covers only the Compose file it reviewed. After a change to that
file, the services don't start again until you review it again. In an open project the watch also
rebuilds the box, as `coop build --egress open` does, when the box's build files change, as a
`--watch` start at a terminal does.

| Field | Meaning |
|---|---|
| `version`, `project`, `compose` | The document version (1), the project's folder and its Compose file. |
| `compose_sha256` | The SHA-256 of the Compose file's bytes. |
| `uses_sha256` | Digest of the approved dependency grants, when present. |
| `daemon` | The Docker daemon's `id` and `endpoint`, when the services use volumes from outside the project. |
| `volumes` | Each such volume: `name`, `writable`, `used_by` (each service and the path inside), `new` when the yes creates it, and an existing volume's `mountpoint` and `created` time. |
| `volume_kind` | `external`, `custom-named`, or both, as the Compose file declares them. |
| `ask_volumes` | Whether the yes approves the volumes. It is false when you approved them before. |
| `images` | The exact local image of each service: `service`, `image`, `id`, and `previous` when it changed since the last approval. |
| `secret_files` | The hidden files the services ask to read: `path`, `requested` when `.agent/project.yaml` lists it, and `new` since your last approval. An entry with `folder` is a [folder co:op cannot read](#folders-coop-cannot-read): each `service` that gets it, and whether it is `writable`. |
| `hidden` | The files that stay hidden whatever the answer, each with its `reason`. |
| `renewal` | A service image changed since the secret files were approved. Declining them then stops the start, as it does at a terminal. |
| `restart_uses` | The `uses:` dependencies that `coop up` started before `coop approve` changed the ports this project uses from them. Only `--restart-uses` restarts them. At a terminal, `coop up` asks about each. |
| `start_uses` | The `uses:` dependencies with `start: auto` that are not running, which the start starts first: each one's `name`, its checkout's `path` and the host `ports` this project uses from it, as `coop approve` recorded them. `uses_sha256` binds them; the `digest` leaves the list out, because the start checks again whether each one runs. |
| `serve` | In a `--serve` review only: the dev server's `command`, `watch`, the project's `egress` (`open`, `filtered` or `offline`) and `services`, true when `coop up` starts the Compose services itself. |
| `needs_terminal` | Why only `coop up` at a terminal can answer this review, such as a path that is not valid UTF-8. |

| Answer | Meaning |
|---|---|
| `--yes` | Approves the review's volumes when it asks about them, and starts. Without a digest it is refused. |
| `--allow-secret-files` | Lets the services read the review's secret files. Without it they stay hidden. |
| `--restart-uses` | Stops and starts again the dependencies in `restart_uses`. Without it they keep running, and the start prints the command that restarts each. |

Each string from Docker or the Compose file is escaped for display, as the terminal shows it, and the
digest covers the values themselves. A start with neither a terminal nor a digest is still refused
when the services use volumes from outside the project.

Any program that runs as you on the host can use these commands. A box can't.

### One URL inside and out

Some services, such as an OIDC issuer like Keycloak, need the same URL in your host browser and in
the app that runs in the box. With open networking, give the service an `expose:` port in
`.agent/compose.yml`:

```yaml
services:
  keycloak:
    image: quay.io/keycloak/keycloak
    expose: ["8443"]               # published on a stable host port
    labels:
      coop.service.scheme: https   # the scheme of its URL
```

co:op assigns a stable host port for each development workspace or loop run, so concurrent stacks
have separate ports. The host port listens only on loopback. Inside the box,
`https://localhost:<port>` reaches the same Keycloak service, so both sides use the same issuer URL
without `host.docker.internal` or broader network access. The box's command starts once these
`localhost` ports accept connections. If one is still closed after about five seconds, the box
reports the service on stderr and starts the command anyway.

The box receives the service's URL in one variable. In the variable, the service is written in
capitals, with every character that is not a letter or digit turned into `_`, so `auth-db` becomes
`COOP_SERVICE_AUTH_DB_URL`. co:op refuses a Compose file where two services with `expose` ports
would share a variable, such as `auth-db` and `auth.db`. For Keycloak:

| Network mode | `COOP_SERVICE_KEYCLOAK_URL` |
|---|---|
| open | `https://localhost:<port>` |
| filtered | `https://keycloak:8443` |

Host tools can read every workspace's service URLs from the `services` field of
`coop fork ls --json`, keyed by `<service>:<port>`.

Two labels set the URL:

| Label | What it does |
|---|---|
| `coop.service.scheme` | Sets the scheme. Without it, an image `coop init` writes gets the scheme of the table above: `postgres://`, `mysql://` for MySQL and MariaDB, `mongodb://`, `redis://` for Redis and Valkey, `memcached://`, `amqp://` and `smtp://` for Mailpit's port 1025. RabbitMQ's port 15672, Mailpit's port 8025 and any other image get `http://`. |
| `coop.service.port` | Sets the port, which must be one of the service's `expose` ports. Without it, the variable holds the first port listed. |

co:op never wraps a service's traffic in TLS, so set `https` only for a service that serves TLS. A
service that exposes several ports, such as a database and its admin page, still gets one variable,
and the box still reaches every port. To put the admin page's port in the variable:

```yaml
    expose: ["5432", "8080"]
    labels:
      coop.service.port: "8080"   # the port in its URL
```

A filtered box can't use the host's URL. It reaches a service only through its approved rule, as
`<service>:<port>`, with the same scheme. The variable holds the first `expose` port the rule
allows, or the `coop.service.port` port. When the rule doesn't allow the labelled port, the box
gets no variable for the service. The services a filtered box starts run on a private network with
no host port, so use open networking for a service your host browser must reach too.

### What a Compose file may do

co:op sends `.agent/compose.yml` to your host's Docker daemon to create the service containers,
and an agent can write that file. co:op therefore validates the file before `coop up` and before
every networked box launch, and starts only services within these limits. The approvals for secret
files and outside volumes still apply.

co:op accepts these service settings:

- `image`
- `command` and `entrypoint`
- inline `environment`
- `volumes` that are named volumes or binds inside the repo, and `tmpfs`
- `ports` published on loopback only, and `expose`
- `healthcheck`, `depends_on` and `restart`
- `working_dir`, `user`, `labels`, `profiles`, `networks`, `stop_grace_period`, `mem_limit` and
  `cpus`

co:op refuses every other setting, and any value that gives a service access beyond its project
container. Run a service that needs one of these yourself:

- `privileged`
- `cap_add`
- a host bind like `/:/host` or `/var/run/docker.sock`
- `network_mode: host`
- `env_file`
- `build`
- a port published on `0.0.0.0`
- a symlink that points outside the allowed project path
- bind options that relabel host files or change mount propagation

A read-only session, such as an investigation or review, can still use service containers, but
every service mount of the repository must also be read-only, with `:ro` or `read_only: true`.
Otherwise the service could change files the agent is not allowed to write. The mount source must
already exist, because Compose can't create a host directory for a read-only session.

Where co:op's [filesystem protection](secrets.md#filesystem-protection-contract) can't run, stop
any Compose service that can write to the checkout, for example with `coop down`, before you start
another service stack. co:op also refuses a mount nested inside a writable service mount, because
on restart Docker could open a path that the service had replaced.

## Dev servers in your browser

When the agent builds a website in the box, you can open it on your machine. List the ports the
dev server listens on in `.agent/project.yaml`:

```yaml
serve:
  ports: [3000]   # the port the dev server listens on in the box
```

Each box for the repo, such as `coop acp` or `coop run`, maps these ports to stable host ports
derived from the repo's path. The URL stays the same between launches and differs between
projects, so one Zed agent definition works for all of them. The box gets each URL in
`COOP_SERVE_URL_<port>`, such as `COOP_SERVE_URL_3000=http://localhost:42076`. When an editor
thread starts, co:op posts a browser link for each port and for the
[project services](#project-services) the session starts. Terminal runs print the port links on
stderr:

```text
Available on this host
  http://localhost:42076 → box port 3000
```

- The dev server must bind `0.0.0.0` inside the box (`vite --host`, `next dev -H 0.0.0.0` and so
  on), because a server on the container's localhost isn't reachable through the mapping.
- Ports bind to your localhost only, never the LAN.
- A box that runs the project's checks, such as `coop fork review --gate` or the checks before a
  merge, publishes none of these ports and doesn't reach the dev server: its checks run on a copy
  of the work and serve nothing.
- Publishing needs networking: `filtered` (the default), which publishes the port on the run's
  gateway, or `open`. See [filtered networking](networking.md).
- When the project sets [`serve.command`](#running-the-dev-server-yourself), the stable host ports
  belong to its dev server: the box of `coop up --serve`, or of a `coop run` with the same command.
  Every other terminal box, such as `coop claude` or `coop run -- npm test`, publishes on free host
  ports that differ between launches, prints those links, and reaches the dev server at
  `COOP_SERVE_URL_<port>`.
- co:op skips a host port that is already in use. `COOP_SERVE_URL_<port>` still holds the
  workspace's assigned URL. When two boxes start in one workspace at the same moment, one gets the
  host ports and the other starts without them.
- An editor session takes a port only while a server in its box listens on it, so a server on
  your host can use the same port the rest of the time. If the port is in use when the box server
  starts, the thread says so and posts no link, and the session takes the port when it frees.
- In an editor session the link always reaches the box the thread is using, including after you
  switch provider or account.
- A box restart, such as an account switch or a rebuild, takes the dev server down with the old
  box. The URL stays the same, so start the server again.

### Running the dev server yourself

Add the command that starts the dev server to `serve:`:

```yaml
serve:
  ports: [3000]
  command: npm run dev -- --host 0.0.0.0
```

Then run:

```bash
coop up --serve
```

In an open project, `coop up --serve` starts the [project services](#project-services) as
`coop up` does. It then runs the command in a box, as `coop run -- npm run dev -- --host 0.0.0.0`
would: the box publishes the ports, gets the `COOP_SERVE_URL_<port>` variables and the project's
network rules, and prints the URLs. The command's output streams to your terminal. Ctrl-C stops
the box and leaves the services running, and `coop down` stops them. The exit status is the
command's.

A filtered box starts only the services its approved network rules name, on its own network, so in
a filtered project the box starts them and `coop up --serve` skips `coop up`. An offline project
starts no services.

A program reads the published addresses from `coop status --json`: each entry of `serve_ports` has
the `port` in the box, the `host` port, and `published`, which is true while the box publishes it. When
co:op cannot read the containers, `published` is left out.

A program starts the dev server with the digest of its review, as
[Reviewed starts for programs](#reviewed-starts-for-programs) describes.

`serve.command` is split into words like `gate:` and never runs through a shell. For pipes,
variables or `&&`, put the steps in a script, or use `bash -c '...'`. It must be one line of at
most 4096 bytes.

To keep the dev server running while its setup changes, add `--watch`:

```bash
coop up --serve --watch
```

With `--watch`, co:op starts the command again when one of these changes:

- the box's build files: the Dockerfile, `.tool-versions` and the files a project Dockerfile's
  build reads. In an open project, co:op rebuilds the box first, as `coop build --egress open`
  does. A filtered project's box runs only a build you approved, so after a change the launch
  asks you to run `coop build --egress filtered`, and co:op tries again until the build is there.
- the Compose file. In an open project, co:op starts the services again first, as `coop up` does.
  A filtered box starts its services itself.
- a file that matches one of the `serve.watch` globs:

  ```yaml
  serve:
    ports: [3000]
    command: npm run dev -- --host 0.0.0.0
    watch: [config/*.json, .env.local]
  ```

  Globs are relative to the repository. `*` matches within one folder and `**` across folders.
  co:op checks the files every 2 seconds, or less often when one check takes longer than a fifth
  of a second. It follows no symlink and looks at no more than 10,000 files and folders. Up to 32
  globs are allowed.

co:op also starts the command again after it crashes: 1 second later, then twice as long after
each crash, up to 30 seconds. A run that lasted a minute resets the delay. A command that exits
with status 0, or that a signal stopped, such as `coop stop`, starts again on the next change.
Your dev server reloads application code itself; `--watch` doesn't watch the source.

Under `--watch`, the command gets no terminal input, so Ctrl-C reaches co:op. co:op stops the box
as `coop stop` does and exits with status 130. The services keep running.

### The dev server in the project's other boxes

While `coop up --serve` runs, the project's other boxes, such as `coop claude`, `coop run`, a
loop's or an editor session's, reach its dev server at the URL your browser uses, such as
`http://localhost:42076`. An agent opens the page you see, with the same API calls, and checks its
changes as the dev server reloads them, instead of starting a second dev server. Each of these
boxes gets `COOP_SERVE_URL_<port>`, and its instructions say whether the dev server was running
when the box started. The project needs no `uses:` entry and no approval: co:op forwards only the
project's own `serve.ports`, and only to the box that holds their host ports, over the kind of
private network [another project's dev server](#using-another-projects-dev-server) uses.

- The box that holds any of the host ports is the one the others reach. In a project with a
  `serve.command` that is the box `coop up --serve` runs, or an editor session's. Without one, the
  first box takes the ports, as [dev servers in your browser](#dev-servers-in-your-browser) says.
- In another box, `localhost:<box port>`, such as `localhost:3000`, stays that box's own, so a test
  server there still works. Use the URL in `COOP_SERVE_URL_<port>`.
- A dev server that starts after the box answers at its URL without a box restart. The box's
  instructions still say that it wasn't running.
- A fork's boxes reach the dev server that `coop up --serve` runs in the fork's folder, at the
  fork's own host ports, never the main checkout's.
- A filtered box reaches the dev server only when it runs filtered too. A dev server with open
  networking runs code the agent can change without network limits, so calling it would take a
  filtered agent past its rules. A box with open networking reaches either.
- An editor session's dev server is the one the other boxes reach while the session's link reaches
  it: they follow the link to another of the session's boxes from their next request. The
  session's other boxes start and wait without serving, and a session never takes the address
  from a box that `coop up --serve` runs. A box started while no session box served has
  instructions that say the dev server isn't running, but it reaches the dev server once it does.
- On Docker this needs Engine 28 or later. On older engines the box says that it can't reach the
  dev server. A dev server that an older co:op started reaches the other boxes after one restart;
  until then their instructions say that they can't reach it, and the launch names the restart.

### Using another project's dev server

One project can use another's dev server, such as a web app that calls an API kept in its own
repository. The API project, the producer, names its ports. The web project, the consumer, lists
the projects it uses and the variables it takes from them.

The producer names a port with the mapping form of `serve.ports`, and may offer other values in
`provides:`:

```yaml
# api/.agent/project.yaml
serve:
  command: .agent/dev
  ports:
    - {port: 5173, name: api, ready: /health}
    - {port: 8083, name: mqtt, scheme: ws}
    - 9000                      # unnamed: other projects use it as "9000"

provides:
  mqtt_path: /mqtt
  api_base: "{api.url}/api/v2"
```

| Port key | What it sets | Default |
|---|---|---|
| `port` | The port the dev server listens on in the box. | required |
| `name` | The name other projects use for the port: lowercase letters, digits and `_`, starting with a letter. | none: the port's number |
| `ready` | What started means: `tcp` (the port accepts connections), or an HTTP path such as `/health` that answers with a 2xx or 3xx status. | `tcp` |
| `ready_timeout` | How long a consumer's `coop up` waits for the port once the dev server starts, from `1s` to `1h`, such as `10m` for a first start that imports data. See [starting the producer](#starting-the-producer). | `2m` |
| `scheme` | The scheme of the port's URL: `http`, `https`, `ws` or `wss`. | `http` |

`provides:` values are text, or templates over the producer's own ports, such as
`"{api.url}/api/v2"`. They are for values that are not secret: co:op refuses a value with `$`, and
[API secrets](secrets.md#api-secrets) stay the only way to give a box a credential.

The consumer lists what it uses:

```yaml
# web/.agent/project.yaml
uses:
  api:
    repo: github.com/acme/api   # the producer's repository
    path: ../api                # where to look for it first
    env:
      API_URL: api
      MQTT_URL: "{mqtt.url}{mqtt_path}"
```

| Key | What it sets | Default |
|---|---|---|
| `repo` | The producer's repository as `host/owner/name`. co:op matches it against the checkout's Git remotes. | required |
| `path` | A folder to look in first, relative to the consumer. | none |
| `start` | `auto`: `coop up` starts the producer's dev server. `never`: only read its values. | `never` |
| `optional` | `true`: a missing producer, or a name the producer's checkout doesn't offer yet, leaves those variables unset with a warning instead of stopping. | `false` |
| `ready_timeout` | How long `coop up` waits for the producer once its dev server starts, from `1s` to `1h`. It replaces the producer ports' own `ready_timeout`. | the longest `ready_timeout` of the ports it waits for, or `2m` |
| `in_loops` | What a loop or editor session uses: `shared`, the dev server you run, or `private`, one of its own, which co:op doesn't start yet. See [loops, editor sessions and forks](#loops-editor-sessions-and-forks). | `shared` |
| `env` | The variables the consumer gets, each a port name, a `provides` name, or a template over them. | none |

A value that is a single name, such as `api` or `9000`, is that port's URL or that `provides`
value. Any other value is text with names in braces. A port offers `{api.url}`, `{api.host}`,
`{api.port}` and `{api.scheme}`, and `{api}` is the same as `{api.url}`. A variable can't start
with `COOP_`, and its value can't contain `$`.

A port's URL is `http://localhost:<host port>`, where the host port is the producer's
[stable port](#dev-servers-in-your-browser) for it. co:op computes it from the producer's checkout,
so the consumer gets its values whether or not the producer is running.

#### Finding the producer

co:op looks for the producer's checkout in this order:

1. the folder or URL you set on this computer with `coop uses set`;
2. the folder `path:` names, when one of its Git remotes is `repo:`;
3. a checkout of `repo:` among the projects you ran co:op in on this computer. Forks don't count.
   When there are two, co:op asks you to choose one with `coop uses set`.

When nothing is found, co:op stops and prints the `git clone` command and the `coop uses set`
alternative, unless the dependency is `optional: true`.

```bash
coop uses                                      # where each dependency resolved, and its values
coop uses set api ../api-2                     # use this checkout on this computer
coop uses set api https://api.dev.example.com  # use a remote dev server
coop uses set api.realm staging                # a value a remote URL can't give
coop uses unset api                            # back to project.yaml
```

With a URL, the producer's first port is that URL. Its other ports and `provides` values come only
from `coop uses set api.<name> <value>`. Until you set them, their variables are unset, and
`coop uses` shows a warning for each.

#### Starting the producer

With `start: auto`, `coop up` in the consumer first checks each such dependency's ports. When one
is not running, co:op runs the producer's own `coop up --serve` in the producer's checkout, with
the producer's settings, image and approvals, and waits until every port the consumer's variables
name is ready, as its `ready:` key defines. When the variables name no port, it waits for all of
the producer's ports. At a terminal, `coop up` shows the producer's latest line of output while it
waits. `coop up --json` lists the producers it would start in `start_uses`.

The wait has three limits:

1. The ready timeout, 2 minutes unless `ready_timeout` sets another, counts from when the
   producer's dev server starts. Setting up its box and starting its services don't count, so a
   first start that pulls images is not cut short. The consumer's `uses:` entry wins over the
   producer's port; with neither, the longest `ready_timeout` of the ports it waits for applies.
2. Past the ready timeout, `coop up` keeps waiting while the producer writes output, such as a
   migration or a seed import, and stops once it has written nothing for 1 minute.
3. However busy the producer is, `coop up` stops waiting 15 minutes past the ready timeout, counted
   from when it started the producer.

When a limit ends the wait, or the producer's dev server stops first, `coop up` stops and prints
the last lines of its output and the command to start it yourself. A producer that is not built or
not approved stops that way too, with its own message: co:op never builds or approves another
project for you.

The producer's dev server keeps running when the consumer's `coop up` ends, and `coop down` in the
consumer leaves it running. To stop it, run `coop down` in the producer's checkout, or
`coop down --with-deps` in the consumer, which stops only the producers that the consumer's
`coop up` started and then runs `coop down` in their checkouts. The producer's output goes to a
log file in co:op's state folder, which the failure message names.

A producer's own `uses:` start the same way when its `coop up` runs. co:op refuses `start: auto`
dependencies that lead back to a project already in the chain, and names the chain, such as
`web → api → web`. Dependencies with `start: never` can form such a loop.

With `start: never`, `coop up` only reports a dependency that is not running.

#### The variables in the box and the services

Each `env:` variable goes to the consumer's box and to every service in its Compose file, with a
copy named `COOP_USES_<NAME>_<VARIABLE>`, such as `COOP_USES_API_API_URL`, for tools that read
every dependency. A service that sets the variable in its own `environment:` keeps its own value,
and `coop up` says so.

In the box, `localhost:<port>` reaches the producer at the URL your browser uses, the way
[one URL inside and out](#one-url-inside-and-out) works for services. co:op makes a private Docker
network for the two projects. The consumer's box joins it, and so does the producer's box that
holds the producer's stable ports, such as the one `coop up --serve` runs, at a fixed address. A
forwarder in the consumer's box connects `localhost:<port>` to the producer's port there. The
network has no route to the internet or to your computer, and no other project's box is on it.
This works with open and filtered networking alike, on Docker Engine 28 or later.
[Another project's dev server](networking.md#another-projects-dev-server) says what a filtered box
allows on it. When both boxes run with open networking, the network sets no limits between them,
and a consumer reaches whatever the producer's dev server reaches or forwards.

The producer's box joins the networks of the consumers approved when it starts. If it was already
running when you approved a consumer's dependencies, restart it once with `coop up --serve`; each
box the consumer starts says so until then. When the consumer's `coop up` started that producer
and `coop approve` changed the ports the consumer uses from it, `coop up` asks at a terminal
whether to restart it. Without a terminal, it prints the command that does:
`coop down --with-deps && coop up`. A start with `--digest` restarts it only with `--restart-uses`. A producer you started yourself is never restarted. Withdrawing a dependency also takes effect when the
producer's box restarts. An editor session's boxes don't hold the stable ports, so they don't serve
consumers. `coop down` removes the networks that no box is on and no starting box is about to join.

When the box can't reach a producer, it gets
the variables, and its instructions say that their URLs don't answer there. A Compose service's
`localhost` is the service's own container, so a service reaches a producer only at an address you
give it yourself.

When a dependency's dev server isn't running as a box starts, the variables are still set, and
the box's instructions name the dependency.

#### The projects that use a producer

An API often needs its callers' URLs, such as the origins its CORS check allows. A consumer's URL is
its own stable serve port, which depends on where it is checked out, so the producer can't write it
down, and it should not list its consumers in `uses:` for that. Instead, the box and the services of
a project with `serve.ports` get the URLs of the consumers whose approved `uses:` resolve to its
checkout on this computer:

| Variable | Value |
| --- | --- |
| `COOP_CONSUMER_URLS` | Every consumer serve URL, joined by commas: the form a CORS list takes. It is set, and empty, when no consumer is approved. |
| `COOP_CONSUMER_<NAME>_<PORT>_URL` | One consumer port's URL. `<NAME>` is the consumer's folder name in upper case, with each character outside A-Z and 0-9 as `_`: `admin-web` serving port 3000 gives `COOP_CONSUMER_ADMIN_WEB_3000_URL`. |

The producer adds the consumers to its own list:

```bash
# api/.agent/dev, the producer's dev server
export CORS_ORIGINS="${CORS_ORIGINS:+$CORS_ORIGINS,}$COOP_CONSUMER_URLS"
exec bin/server
```

A second web app, an admin app or a fork of the web app is allowed once its `uses:` are approved,
with no change to the producer's repository. Only consumers you approved count, and the producer
approves nothing: it reads the approvals its network join reads. Two checkouts with one folder name
that serve one port, such as two clones named `web`, would give one variable name: the checkout
whose path sorts first keeps it, and both URLs stay in `COOP_CONSUMER_URLS`. `coop uses` in the
producer lists its consumers and the variables.

The producer reads the list when its box starts, the same moment it joins the consumers' networks.
A consumer approved while the producer runs appears after the producer restarts, as described
above: each box the consumer starts says to restart it until then. A change to a consumer's own
`serve.ports` also appears when the producer restarts, and nothing says so.

#### Loops, editor sessions and forks

A loop, a review or an editor session never starts a producer. With `in_loops: shared`, the
default, it uses the dev server you run: it gets the variables, and when the producer isn't
running, its instructions say so. With `in_loops: private`, the dependency is meant to get a dev
server of its own for each run. co:op doesn't start one yet, so such a run gets none of that
dependency's variables, and its instructions say so. `coop up`, `coop run` and an agent you start
in a terminal always use the shared one.

A new fork of the consumer gets a copy of the main checkout's `coop uses set` answers and approval
when you create it; approvals you give the main checkout later don't reach it. Its `path:` is
relative to the fork's folder, so a dependency that resolves to another checkout there needs
`coop approve` in the fork. A fork of the producer has ports of its own; to use it, point at it with
`coop uses set <name> <fork folder>`.

#### Approving dependencies

`uses:` is in the repository, so an agent can change it. `coop approve` lists each dependency: its
repository, the checkout or URL it resolved to, its `start` and `in_loops` policy, and the ports a
box may reach, each as its host port and the producer's own port. After any change to these,
including a `coop uses set`, `coop approve` asks again. `coop uses` says when the dependencies are
not approved.

## Keeping the box current

```bash
coop update              # the binary, then the project's box image
coop update --self-only  # only the coop binary
coop update --box-only   # only this project's box image
coop update --check      # report updates and builds, change nothing
```

`coop update` prepares the image for the project's network mode, using the definitions of the
co:op version it installed. A filtered project keeps co:op's client image, and an open or
offline project gets fresh OS packages. See [stable and fresh rebuilds](#stable-and-fresh-rebuilds).

If GitHub has a newer release, `coop update` downloads its versioned archive and checksum, verifies
the archive and replaces the `coop` binary atomically. The checks are the ones `install.sh` runs,
described in [Verifying a download](install.md#verifying-a-download).

When the binary is not replaced:

- A dev or source build, or a binary that is already current or newer, skips the self-update and
  still prepares the image.
- If `coop` is installed somewhere it cannot write, such as a package-manager prefix, the
  self-update fails. Update co:op with the tool that installed it. `coop update` still prepares the
  image, then exits 1. `coop update --self-only` stops at the error.

### A newer co:op repairs its own box

After `coop update --self-only` or `go install`, the installed co:op can use a different box
definition from the one the shared image was built with. The next interactive launch rebuilds that
image before it starts the agent. A filtered run also checks the new base with the gateway.

- co:op never rebuilds an image for its age alone. Once the image is 30 days old, an open or
  offline launch prints a note to run `coop update`.
- An image co:op did not build (`COOP_IMAGE`) is never replaced.
- If your container runtime is stopped, start it and try the launch again.

### Stable and fresh rebuilds

The base image a rebuild starts from depends on the command:

| Command | Base image | Result |
| --- | --- | --- |
| `coop build` (stable) | fixed to a specific image digest | rebuilding uses the same OS and runtime |
| `coop update`, filtered project | co:op's client image | the OS and runtime change only with a co:op release |
| `coop update`, open or offline project (fresh) | rebuilds with `--pull --no-cache` | refreshes OS packages. The shared Docker base keeps the Node digest fixed for filtered runs. Other builds use the current `node:26-trixie-slim` image |

### Agent clients

All standard co:op boxes use the same fixed versions of the agent CLIs and ACP adapters: plain
runs, filtered runs, loops, presets and editor sessions. These are the versions checked for this
co:op release, and co:op verifies Grok's binary against its checksum. Each client's updater is
disabled, so the versions change only with co:op.

With open or offline networking, you can use other client versions in a custom image selected
with `COOP_IMAGE` or built from an `.agent/Dockerfile` on another base. The checks for co:op's own
image do not cover those clients. Filtered runs require co:op's client image and reject images
that replace its clients.
