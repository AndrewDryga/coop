# Review and merge agent forks

A fork is a temporary local clone of your repo where an agent can work. You review its changes and
decide whether to merge them. New forks copy local Git objects so a change to the fork's
object files cannot change those files in your project. Allow disk space for that copy,
especially for repositories with large histories.

Older forks may still share Git objects with the project. Before a writable launch,
co:op separates those files in the managed fork. It keeps staged changes and local
edits in place. If there is too little space, free some disk space and retry the
command. Completed copies are reused.

An ordinary fork's `origin` is your local project, so a `git push` to `origin` doesn't reach
GitHub or wherever you host the code. The fork starts from your last commit. Apart from
[files your services need](#what-a-new-fork-gets), uncommitted and Git-ignored files stay behind.
Secrets already in Git history are copied.

`coop init` commits nothing, so a fork made right after setup starts without `AGENTS.md`, the
skills and the other files setup wrote. Commit them before the first fork:

```bash
coop init --commit  # lists the setup files that aren't committed, then asks
```

The commit holds only those files. Your `.tool-versions` is one of them only while its last lines
are the ones `--pin-tools` added and your last commit lacks them. A `.tool-versions` you wrote and
never committed is not: commit it yourself, because the box Dockerfile copies it and a fork's box
cannot be built without it. `coop init --plan --json` has a notice with the command while that is
so. Other staged changes stay staged, and co:op leaves your other
changed, untracked and ignored files as they are. Your Git settings choose the author, and the
commit is unsigned unless you add `--sign`. co:op refuses during a rebase, merge or cherry-pick, and when Git has no
`user.name` and `user.email`. Without the commit, the fork's agent may write its own `AGENTS.md`,
which then conflicts with yours at the merge.

If setup created the commit but stopped before updating the staging area, retry the
same command with the original digest and options. co:op checks the commit and
finishes the index update without signing again. If you changed branches or edited
the staging area, inspect `git --no-optional-locks status` and `git diff --cached`
before deciding what to keep.

Commit hooks do not run for this commit, and co:op says so (`Hooks:  not run`). A hook is a
program in the project, in a folder an agent's box can write, and co:op never runs a project's
code outside a box. So the project's own commit checks did not see these files. To have them
checked, commit the files yourself with `git commit`.

Open a fork, let the agent work, review its changes, then merge them:

```bash
coop fork perf codex   # create ../<repo>-forks/perf and run codex
coop fork perf         # reopen it and continue codex's last session
coop fork ls           # state, branch, changes and last activity
coop fork review perf  # a summary of the changes, then the diff
coop fork merge perf   # rebase its commits onto your branch
coop fork rm perf      # or delete the fork and its work
```

`coop fork <name> <target>` creates a fork, and `coop fork <name>` reopens it. The target is an
agent, or an agent with a model and account. With a preset, the preset's lead runs the fork:

```bash
coop fork perf codex                   # an agent
coop fork perf codex:gpt-6-astra@work  # a model and an account
coop fork perf frontier                # a preset
```

The network options (`--egress`, `--allow-domain`, `--egress-rules`) work as for any run. See
[networking](networking.md). The [overview](https://coop.dryga.com/docs.html#forks) has a short
introduction to the workflow.

An ordinary fork keeps the agent's edits out of your checkout while it works, but you still need to
trust what it writes. Git or editor settings the agent writes can run code when you open the
fork on your computer. Use
[`--isolated`](#isolated-write-forks) to keep later commits out of the fork and have co:op check
its commits before they enter your checkout.

## What a new fork gets

A new fork inherits your Git identity, signing-key setting and global Git ignore file. co:op also
copies the existing files listed under
[`services.require_real_files`](box.md#secret-files-in-services), and the regular files that Compose
binds from the same directories, such as a generated key's certificate. The copies are independent.
Reopening the fork leaves them unchanged, and co:op keeps a file the fork already has.

A new fork also gets a copy of your project's approvals:

- network approvals
- service approvals
- project-build approvals
- file approvals from `coop approve --case-exposure` and `coop approve --share-file`, for [ignored](box.md#local-editor-settings) and [tracked](secrets.md#show-one-tracked-file) files
- [accounts selected by the project](agents.md#accounts-selected-by-a-project) and [private folder settings](box.md#private-folders-boxprivate)
- [`uses:`](box.md#using-another-projects-dev-server) and [`mcp:`](integrations.md#project-mcp-servers) approvals, with
  your `coop uses set` answers

The copies have the same approved inputs and restrictions, so co:op can build the fork's own image
from unchanged approved files without asking again. An approved service volume that is external or
has its own `name:` is the same Docker volume in the fork and in your project.

New network rules, a changed Compose file, changed build files and changed `uses:` or `mcp:`
entries need approval in the fork.
Approvals you give your project later don't reach an existing fork. Approve the changes in the
fork's folder:

```bash
cd "$(coop fork path perf)"
coop approve                   # new network access
coop build --egress filtered   # new build files
```

Recreating the fork with `--fresh` copies your project's approvals again.

co:op refuses to copy approvals when your project's identity or its stored approval records are
invalid. A network approval you withdrew at a fork's path stays withdrawn, even if you recreate that
fork. Run `coop approve` in the fork to grant access again. Removing a fork removes the fork's
approvals and keeps your project's.

## Automatic forks

In a project's Super Agent conversation, open **Quick settings** beside Full size.
Turn on **Auto forks** to let the agent start
independent groups of Todo tasks in parallel. Ask it to split the work into
forks. Each group gets a console where you can follow the loop or stop it.
The setting starts off and lasts for this conversation in the running app.
Turning it off leaves existing loops running.

A loop sends review findings back for fixes. It merges locally onto the
original branch only when the whole group passes review and the project's
checks pass on the rebased work. Groups merge one at a time. If files
conflict, the fork's agent gets one attempt to resolve them in its own checkout.
The result goes through review and project checks again. An unresolved or
second conflict, a failed check or a request for permission leaves the fork for you.
The command keeps the fork and never pushes.

Before you start, commit the project setup and [set up your checks](#run-your-checks-before-a-merge).
Check out the branch you want to merge into and commit or set aside any changes to tracked files.
In a terminal, use a new fork name and repeat `--task` for each Todo task you want to include.

```sh
coop fork cleanup codex --auto-merge --task 2026-12-27-cleanup
```

`--auto-merge` runs an ordinary fork in the foreground with the project's approved network settings.

## Run the task queue in a fork

With `--loop`, a fork works through your task queue unattended:

```bash
coop fork api codex --loop -d   # work the queue in the background
coop fork logs api -f           # follow its log from the latest run
coop fork logs api -f --all     # follow it from the first run
coop fork logs api --task <id>  # only that task's attempts
```

| Option | What it does |
|---|---|
| `--loop` | Works through the project's task queue. |
| `-d`, `--detach` | Runs the loop in the background. It implies `--loop`. |
| `--task <id>` | Takes only the project task with this full ID. Repeat it for more; they are taken in the order given. With `--stop-after-review`, the fork stops after that task. |
| `--stop-after-review` | Stops once a task passes review. See [Merge each task as it passes review](#merge-each-task-as-it-passes-review). |
| `-t`, `--tasks <path>` | Chooses a task queue, even one outside the project. Repeat it for more. |
| `--peer <target>` | Starts a read-only peer the agent can ask. The target has no `@account`. Repeat it for more. |

[The loop](loop.md) explains how iterations work. [Parallel forks](loop.md#parallel-forks) shows how
to run several forks at once and how `--tasks` chooses a queue.

In an ordinary fork loop, the built-in worker edits a private copy for its assigned
task. Run the same loop again to pick up unfinished work, including a paused Git
operation. The fork shows the commits once co:op verifies the task and installs
them. Your Git settings, index and other branches stay separate. If a change can
run on your computer, `coop approve` in the parent project shows the task, fork
and full update. Resume the loop after approving it. Declining leaves the fork
unchanged and keeps the worker's draft for correction. Removing the fork also
removes its private drafts.

In an ordinary fork, a task reviewer with `writes: repo` works in a private copy.
Retries keep that copy. The reviewer can commit fixes without changing your Git settings
or staging. co:op checks the task and the commits before advancing the fork. If the update
changes files that can run on your computer, use `coop approve` in the parent project,
then resume the fork loop. The review continues after the update. Approval alone does
not complete the task. If you edited the fork in the meantime, co:op keeps your edits and
reports where it saved the reviewer's work.

`coop fork ls` shows each fork's state and last activity, then its agent, branch, tasks and changes.
A summary line at the end counts the forks and names the ones that failed, conflict with your
branch or are ready to merge:

```text
Forks

  api · ready to merge · updated 4 minutes ago
    Agent: codex
    Branch: api
    Tasks: 1 ready to merge
    Changes: +88 −6

1 fork · 1 ready to merge: api
Review a fork: coop fork review <name>
```

| State | What it means |
|---|---|
| `background loop running` | A loop started with `-d` is working on a task. Follow it with `coop fork logs <name> -f`. |
| `waiting to start services` | Its box must wait for other boxes before it can start its project services. Those boxes are on the next line. |
| `stopped` | co:op refused the loop, or the loop failed. The reason is on the next line. |
| `idle` | Nothing runs. A loop that found no task to take, because the queue is empty or other agents hold the remaining tasks, says so on the next line and in its log (`coop fork logs`). |
| `ready to merge` | The reviewed work can merge. |
| `conflicts with your branch`, `changed after review` | The reviewed work can't merge as it is. See [Land it](#land-it). |

A loop that stops prints a `Continue:` line with the exact command that started it, including its
agent and options. `coop fork <name> --loop` also resumes the loop, with the fork's saved target.
`coop tasks watch` shows the project's tasks and every box, including when the status of the process
that controls a fork loop is stale or unknown.

### When a fork's task needs your decision

When a task needs your decision, it waits in `coop tasks decisions` while the fork continues with
its other tasks. The fork stops only when nothing else is left. Answer from the project:

```bash
coop tasks decisions -i  # each waiting question in turn
coop tasks unblock stripe-signatures "B — reject unsigned events."
coop fork api --loop -d  # resume a stopped fork
```

A running fork takes the task again on its next pass. An answer you write into `decision.md`
yourself still needs `coop tasks unblock <id>` to return the task to the queue. `unblock` also finds
a task in a queue you gave the fork with `--tasks`. When you run `unblock` in the fork's folder, it
answers the task in the project.

### Merge each task as it passes review

A fork loop makes its reviewed work ready to merge only when it has no other task to take. To merge
each task as soon as its review passes, add `--stop-after-review`. The fork then stops before it
takes another task, and `coop fork ls` shows it as `ready to merge`. Merge it, let the merge delete
the fork, then run the same command again for the next task:

```bash
coop fork api codex -d --stop-after-review  # stops, ready to merge
coop fork merge api --yes                   # merge, then delete it
coop fork api codex -d --stop-after-review  # a new fork, next task
```

If you stop a loop during its final review, run `coop fork <name> --loop` again to finish the
review. Until the review ends, the fork takes no new task and `coop fork merge` refuses to merge it.

A fork stopped this way under co:op 17.1 or earlier can leave its task in progress with its
commit at the fork's `HEAD`, and the fork's worker cannot close the task over that commit. Check
the commit, stop the fork, and accept the commit from a terminal in the project:

```bash
coop fork stop api
coop tasks unblock stripe-signatures
coop fork api --loop -d
```

co:op accepts only the one commit with the task's `Coop-Task` trailer at the fork's `HEAD`, made
after the fork took the task. The fork's next worker closes the task without a new commit, and the
final review checks that commit as usual.

A fork you keep after merging takes no new task. Its files stay so you can read them, and co:op
refuses to run a loop in it. Recreate the fork with `--fresh`, or use a new fork.

## Isolated-write forks

Use an isolated fork for work you don't trust yet. co:op checks every commit of an isolated fork
before it enters your checkout. Create one with `--isolated`:

```bash
coop fork research codex --isolated
coop fork research                 # reopen it, still isolated
coop fork review research --stat
coop fork merge research --yes
```

An isolated fork keeps its own Git metadata and object files. The fork starts with a copy of your
repo's branches as they were when you created it, so the agent can read their history. co:op copies
none of your repo's later commits into the fork, even when a merge conflicts or succeeds.

The fork has no Git remote, so a `git fetch` in it can't reach your repo, and its `origin/*`
branches stay as they were at creation. co:op also prevents the box from mounting your checkout or
its Git storage, including through another path, a service or a volume that co:op inspects.

Isolated forks also get their own agent settings and conversation history. Reopening the
fork keeps that history, including editor conversations when you switch accounts. Reusing a
fork name starts with fresh storage. Your existing sign-ins still work.

The first time you reopen an older isolated fork, co:op copies conversations it can match to
that workspace. It leaves the original history in the project and starts with separate settings.
Editor threads keep their provider when co:op can match the saved conversation. If you used
the same `COOP_WORKDIR` for several checkouts, open the original project with that working
directory to find conversations that co:op could not assign to one fork.

Finish any open sessions in the old version before reopening the fork. An older version
can still write to the original history. The copy happens once for each agent and account.

A fork stays isolated when you reopen it, run a loop in it or connect an editor session to it. You
can't convert an existing ordinary fork, so create a new isolated one. `coop fork ls` marks an
isolated fork with `Isolated: yes`, and `coop fork ls --json` has an `isolated` field for every
fork.

### What an isolated fork copies

An isolated fork also gets its own copies of your submodules and Git LFS files.

co:op recreates each initialized, unchanged local submodule from its exact commit, with its own
storage, and never copies the submodule's raw Git metadata. `coop fork review` and `coop fork merge`
refuse an isolated fork whose commits change a submodule commit or `.gitmodules`, so make those
changes in your own checkout.

co:op copies Git LFS files from Git's default cache in the common directory and verifies them
without network access. co:op refuses missing or corrupt files and a custom `lfs.storage`.

### Storage you share with the fork

Isolation doesn't make shared storage private. Other processes can still change provider folders,
caches or service data that you choose to share with the fork. If you don't trust those processes,
use private storage or read-only sources.

- co:op must be able to inspect the files in mounts you add, service mounts and existing volumes. If
  a path exists only on the Docker daemon's machine, or co:op can't read it on your computer, co:op
  refuses the mount. Use a separate bind mount whose contents co:op can inspect. co:op's own private
  volumes are exempt only when co:op can identify them exactly.
- An ordinary fork reuses the project's download cache. Each isolated fork keeps its own
  cache across sessions, including through a linked parent directory or with the parent's policy.
  Recreating a fork starts a new cache. Publication checks reuse downloads only for the
  same fork and candidate tree.
- Dependency and toolchain caches you enable are shared storage you choose to trust. co:op checks
  their exact local volume-driver configuration, but can't promise that daemon contents it can't
  read are safe or independent. co:op refuses custom cache drivers and caches backed by bind mounts.
  This exception also covers the fork's [private folders](box.md#private-folders-boxprivate), but
  not other extra volumes or service volumes.

### Reviewing an isolated fork

When you review an isolated fork, co:op copies the fork's committed history into private storage and
rebases the copy onto the commit of your repo that it recorded. Your checkout, the fork's files and
your repo's Git refs stay unchanged, so you can review while your checkout has uncommitted changes.

The summary lists the fork's own commits, not the rebased copies. When that rebase conflicts, the
review still prints the summary, exits 1 and names the two options in
[When an isolated fork conflicts](#when-an-isolated-fork-conflicts). `--json` prints it with
`checks.state` set to `conflict` and the conflicting paths in `checks.conflict_files`, with or
without `--gate`. With `--open` the review prints only
the two options. If the conflict is of the fork's reviewed commits, `coop fork ls` then shows the
fork as `conflicts with your branch`, as after a refused merge. When the rebase has no conflict, the
review closes a conflict that an earlier merge or review recorded for those commits, and
`coop fork <name> --loop` stops refusing to run because of it.

`review --open` and `COOP_REVIEW_CMD` show a private copy of the committed files. co:op prints the
copy's path and the command that removes it, and deleting the fork removes the copy too. Edits you
make in the copy are never merged.

Use only an editor, difftool or review command you trust to run on your computer. `coop fork open`
opens the agent's own files, not a private copy, and Git or editor settings in those files may run
code on your computer.

The agent also writes the fork's Git hooks and Git config, and plain `git` in the fork runs the
programs they name on your computer. So every Git command co:op prints for you to run in a fork
starts with `git -C <fork> --no-replace-objects -c core.hooksPath=/dev/null -c core.fsmonitor= …`,
the settings co:op's own Git commands use. With them, the fork's hooks, fsmonitor, pager, editor
and signing programs don't run. The command also ends with `-c protocol.allow=never` and one
`protocol.<name>.allow=never` for each transport, so it can't connect anywhere. Git fetches a
missing object without being asked when a repository is a partial clone, and that fetch would run
the transport programs the fork's config names. Filter and merge drivers that the fork's Git
config names still run.

### Merging an isolated fork

Before the merge, your checkout must be clean and on a branch. co:op also checks the exact Git index
and the contents of tracked files. Hidden index flags, or an `index.lock` that co:op can't account
for, stop the merge. Incoming files can't overwrite untracked or Git-ignored files in your checkout.
co:op never merges untracked files from the fork, including Git metadata for a new nested
repository.

co:op inspects every incoming commit, including changes that a later commit removes. co:op refuses
the following, and `--force` cannot bypass the refusal:

- unsafe paths or file modes
- changes to submodules, nested Git repositories or `.gitmodules`
- files that run code on your computer without you starting them
- files the box hides: secret-looking filenames and paths matched by a `.coopignore`
- a `.coopignore` that a commit adds, edits or removes
- tasks added to or changed in your task queue
- new or changed npm install scripts
- what looks like a secret in a line a commit adds
- files over 5 MiB

You can still merge build files that run only when someone starts them, such as a Makefile. Your
`gate:` command runs on a separate temporary copy, in a box with the same limits on mounting your
checkout. All the checks in one run share that copy. They can set local Git options, update
submodules and use sparse checkout. Restore the checked files and index before the checks finish.
co:op verifies the result and discards the copy, including its Git settings.

If the rebase fails, co:op keeps the fork and prints its path and a commit that must stay unchanged.
Keep that commit and the history before it, fix only the later commits, then review again. If
signing failed, check the signing settings in your global Git config first. Don't run the recovery
commands Git prints, because they refer to a temporary copy that co:op has already removed.

If you keep the fork after a merge, the next merge starts after the fork commit that was already
merged.

A reviewed fork with no code changes can still complete its assigned tasks. `merge --all` skips a
fork only when it has no new commits and no task records to finish. co:op completes tasks from the
exact commits it reviewed.

### When a merge is interrupted

If you cancel a merge, or co:op refuses it before it starts, your files, index and refs stay
unchanged and there is nothing to resume. The next merge asks for confirmation and runs the checks
again.

Once co:op starts changing your checkout, it records each step in a journal, and an interruption can
leave the checkout partly updated. Keep the exact reviewed changes and the journal, then run
`coop fork merge <name>` again. co:op can resume only if the checkout exactly matches its original
clean state or the complete merged state recorded for that merge.

For an isolated fork, if co:op finished checking the files and recorded that the branch update
had yet to start, the retry can finish that update without writing the files again. It checks
the files, staging, branch and task checklist again first. If an earlier attempt might have
already moved the branch and the branch is back at its old commit, co:op leaves it there.
It keeps the journal and the reviewed copy so you can check what happened.

Other reasons recovery can stop include

- unrelated edits
- a partly updated checkout
- a changed branch
- an `index.lock` it can't account for

Never reset, stash, delete a lock you can't identify, or remove and recreate the fork to get past
this check.

## Re-entry resumes the session

A fork saves the target you created it with: agent, model, effort and account. co:op never replaces
them with another agent, model or account. To switch, pass a target, and the fork saves the new one:

```bash
coop fork perf codex:gpt-6-astra@work  # saves this target
coop fork perf                         # the same model and account
coop fork perf --loop -d               # a loop with them too
coop fork perf claude                  # switches, saves claude
```

If the saved account was removed, co:op refuses to start the fork with that target. `coop fork ls`
shows each fork's agent.

A fork made from a preset saves the preset the same way. Reopening the fork, or resuming its loop,
runs the preset again with its lead's model and account, its roles and its fallback models:

```bash
coop fork perf frontier    # saves the preset
coop fork perf --loop -d   # the preset again, as a loop
coop fork perf acp         # the preset in your editor
coop fork perf acp claude  # another agent in your editor
```

If the preset no longer loads, co:op refuses to start the fork. `coop fork perf acp` runs the preset
in your editor the way `coop acp frontier` does, including the fallback models when the lead
reaches a usage limit. The editor session stays on that preset. To run another agent in the editor,
pass a target.

Reopening a fork also resumes its last conversation. co:op saves a session ID for each fork, agent
and account in the fork's Git-ignored `.coop/` folder, and uses the ID to resume that exact session.

If the saved ID is missing or the agent no longer has that session, co:op starts a new session.
co:op never resumes another conversation because it is the newest in that directory. Switching
agents or accounts starts or resumes the session of that agent and account, and copies no
conversation between agents.

co:op allows one interactive Codex process at a time for each account and working directory inside
the box. A second process stops with an error you can retry, so co:op can't save the wrong session
ID. Codex processes started outside co:op ignore this lock, so don't start one for the same account
and working directory while co:op starts a new fork session.

| Flag | What it does |
|---|---|
| `-c`, `--continue` | Continues the last session. Reopening a fork does this without the flag. |
| `--new` | Starts a new session for the fork's agent and account. The fork's files stay. |
| `--fresh` | Deletes the fork, then creates it again from your current branch with the same target or preset. Without an interactive terminal, it requires `--yes`. |

```bash
coop fork perf --new    # a new conversation, the same files
coop fork perf --fresh  # a new fork from your current branch
```

### Delete or recreate a fork

`coop fork rm` and `--fresh` also delete the fork's service containers and Docker volumes with their
data, including its [private folders](box.md#private-folders-boxprivate). Both refuse while the fork still holds assigned tasks, a merge candidate, proposed tasks or
unfinished cleanup, and the worker API's session discard refuses too. `rm` and `--fresh` continue
only with `--force`, which can:

- stop the fork's background loop
- discard unmerged commits and uncommitted changes
- return the fork's assigned tasks to the project's queue
- discard the reviewed changes that wait to merge
- discard tasks the fork proposed that are not in the project's queue yet

```bash
coop fork rm perf               # asks before it deletes
coop fork rm perf --force       # also discards its work
coop fork perf --fresh --force  # the same, then a new fork
```

`--yes` skips the confirmation. Blocked tasks stay blocked, and proposed tasks already added to the
project's queue stay there. A returned or blocked task has its subtasks unticked, because the work
they recorded is deleted with the fork. The task's `log.md` lists the unticked subtasks, and a
returned task's `state.md` no longer describes the discarded work as done. Check `coop fork ls` and
`coop fork review` before you discard a fork. On `coop fork merge`, `--force` has a different
effect, which [Land it](#land-it) explains.

A task whose folder, or whole task queue, was deleted after the fork took it stays assigned to the
fork, also when the task is added to the queue again. Other forks and `coop loop` skip the task, and `coop tasks`
commands on it refuse and name `coop fork rm <name> --force`. Only that command ends the assignment:
it deletes the fork and leaves any new folder of the task as it is.

`--force` stops the fork's background loop, but any other box of the fork that is open or waits for
cleanup, such as an editor session's, makes `rm` refuse even with `--force`. The refusal names the
`coop stop` command for each box. A fork folder that holds nothing but empty folders counts as
deleted: `coop fork ls`, `coop status`, `coop fork logs` with no name, `coop fork merge --all`
and shell completion do not treat it as a fork, `rm` removes it with the fork's records, without
`--force`, and `coop fork <name> <target>` makes a new fork in its place. A deletion first moves the
fork's folder away from its name. If the deletion stops partway, `coop fork ls` shows the fork as
`partly removed` (`partly-removed` with `--json`), and shell completion offers its name after
`coop fork rm`; run `coop fork rm <name>` again to finish it. Until then, `coop fork <name>` and
`coop fork logs`, `merge`, `review`, `open` and `path` with its name refuse it and name that
command. They do the same for a fork whose creation was interrupted, for example by a restart of your
computer: delete it with `coop fork rm <name>`, then create it again.

co:op keeps each project's fork records in its private state until you delete the forks, so a
repository you delete without `coop fork rm` leaves its records. To remove them, run this at a
terminal, from any folder:

```bash
coop fork rm --gone
```

The command lists the repositories that no longer exist, then asks before it removes their records
and any record folders that hold only unused lock files. `--yes` skips the question, but the command
still needs a terminal. co:op also removes unused lock files and record folders that hold only them
once a day, when it starts a box; it never removes a record without this command.

A repository counts as gone only when it and its forks folder are missing, while the folder that
held the repository still holds other files and is on the same disk as the folder above it. co:op
keeps the records of every other repository: one on a disk that isn't connected, one whose whole
parent folder was deleted, and one that co:op can't match to its records, such as a repository whose
forks never took a task. A repository you moved loses its fork records.

## Review

`coop fork review <name>` prints a summary of the fork's changes, then opens the diff in your pager.
`coop fork review api --stat` prints only the summary:

```text
Changes in fork api
  Into: main
  2 commits · 3 files · +88 −6

Commits
  9c41e2a webhook: verify Stripe signatures
  3a7f0db webhook: dedupe replayed events by id

Files
  code:
    M  src/webhook/handler.ts  +40 -6
    A  src/webhook/verify.ts  +24 -0
  tests:
    A  tests/webhook.test.ts  +24 -0

Project checks will run when you merge.
```

The summary has:

- the commits
- the reviewed commit, for a fork whose loop reviewed its tasks: the commit that passed review and
  its round. A fork commit that is not that one is listed as not reviewed. After a
  [conflict](#when-forks-conflict), the round is a rebase of the one before it: the summary names
  the commit of your branch it was rebased onto and the checks the agent reported for the rebased
  commit, or `none`. co:op did not run those checks. Later rounds that add commits on top keep
  these lines, for example `Round 2 is round 1 rebased onto main at 1a2b3c4` under a round 3. The
  summary shows only the latest rebase.
- the agent's notes, labeled as the agent's own account of its work: the last 12 lines of each
  task's `log.md`, under the task's title. A task with no notes is left out. Notes of a task whose
  record is unchanged since a round before that rebase are marked with the earliest such round, as
  in `written for round 1, before the rebase`: they do not describe how the conflict was resolved.
- what the merge policy flags, from the same scan that `coop fork merge` runs
- the changed files that run on your computer, each with a sentence that says when. See
  [Files that run on your computer](#files-that-run-on-your-computer).
- the changed files: config and instructions first, then code ordered by the number of changed
  lines, then tests and docs
- whether your `gate:` checks will run when you merge

The counts and the diff cover only the fork's commits. Uncommitted and untracked files are not
merged. To include them, open the fork, commit the work you want, then review again.

If `git pull --rebase` or `coop sign` rewrote your branch's unpushed commits after the fork was
made, the fork still holds the old copies of those commits under its own. For a fork with tasks,
the review, the merge policy scan and the merge leave those copies out. A commit counts as a copy
only if it sits under all of the fork's own commits, binds none of the fork's tasks, and your branch
has a commit with the same author, the same message and the same line changes. The merge replays
only the commits above the copies, so a copy never lands. Any other commit is read as the fork's
work. A fork without tasks, and an isolated fork, are always read from the commit where they left
your branch.

These flags change how you review:

| Flag | What it does |
|---|---|
| `--stat` | Prints the summary and skips the diff. |
| `--tool` | Opens each changed file in your GUI difftool. |
| `--open` | Opens the fork in your editor. For an isolated fork, the editor gets a private copy of the committed files. |
| `--gate` | Rebases a temporary copy of the fork onto your branch. Your `gate:` checks run in a box on a separate copy. They can write ignored build output and change local Git settings. The review fails if they leave a Git operation unfinished, change the branch, HEAD, index or tracked files, or add a file the project doesn’t ignore. |
| `--json` | Prints the review as JSON for a program: commits, files, findings, the checks and the diff. See [JSON output](configuration.md#json-output). |

```bash
coop fork review api --stat --gate  # the summary and your checks
coop fork review api --tool         # each file in your difftool
coop fork review api --open         # the fork in your editor
```

`--gate` exits 0 when the checks pass, or after a clean rebase when no `gate:` command is set, and
exits 1 when the checks fail or the rebase conflicts. Your repo's and the fork's refs, branches and
files stay unchanged. Your review tool sees the original preview, including when the checks
fail. co:op removes the copies once their users have stopped. You can combine `--gate` with
`--stat` or `--tool`, but not with `--open`, because an editor can return before you close its
window.

If co:op reports that your temporary folder is visible to an agent, set `TMPDIR` to
a folder outside the project, the fork and co:op's settings folders, then retry.
co:op checks where the folder points before it creates the review copy.

When the rebase of a fork's reviewed commits conflicts, the review prints the same next step as a
refused merge, and `coop fork ls` shows the fork as `conflicts with your branch`. See
[When forks conflict](#when-forks-conflict). co:op knows that conflict only for the commits the
review rebased. After your branch or the fork gets a new commit, `coop fork ls` shows the fork as
it did before the review, and the next review or merge checks it again.

When that rebase has no conflict, a conflict that an earlier `coop fork merge` recorded for the
fork's reviewed commits is closed, and `coop fork ls` stops showing it. This happens only while no
box of the fork runs, and only for the fork commit and the commit of your branch that the review
rebased.

To review in your editor's source control panel, run `coop fork open <name>`. co:op opens the fork's
folder with the first of these that is set:

1. `COOP_EDITOR`, which only co:op reads
2. `git config --global core.editor`, your normal Git editor. co:op reads only the global value,
   including files it `[include]`s.
3. a GUI editor found on `PATH`, tried in this order: `cursor`, `code`, `zed`, `idea`, `subl`
4. `$VISUAL` or `$EDITOR`

If both `code` and `zed` are installed, step 3 picks `code`. To choose the editor yourself, set one
of the first two. `git commit` uses `core.editor` too:

```bash
git config --global core.editor "zed --wait"  # git commit too
export COOP_EDITOR=zed                        # co:op only
```

co:op runs the editor command as written, so with `core.editor = "zed --wait"` your terminal waits
until you close the window. To get the terminal back at once, set `COOP_EDITOR` without `--wait`, as
in `COOP_EDITOR=zed`.

`--tool` runs `git difftool`, which opens each changed file in your `diff.tool`. co:op uses only the
`diff.tool` in your global Git config and that tool's command. Without one, co:op shows the plain
diff. Register a tool once:

```bash
# VS Code
git config --global diff.tool vscode
git config --global difftool.vscode.cmd \
  'code --wait --diff "$LOCAL" "$REMOTE"'

# Zed
git config --global diff.tool zed
git config --global difftool.zed.cmd \
  'zed --wait --diff "$LOCAL" "$REMOTE"'
```

JetBrains, Meld, Beyond Compare, vimdiff and others work the same way. `git difftool --tool-help`
lists the tools Git already knows.

To review with a TUI or a script of your own, set `COOP_REVIEW_CMD`:

```bash
export COOP_REVIEW_CMD='cd "$COOP_FORK_PATH" && lazygit'
```

co:op runs the command with `sh -c` and sets these variables in its environment:

| Variable | Holds |
|---|---|
| `COOP_FORK_PATH` | the fork's folder |
| `COOP_FORK_NAME` | the fork's name, such as `api` |
| `COOP_REVIEW_REF` | the Git ref that holds the fork's commits, for comparisons such as `HEAD...$COOP_REVIEW_REF` |

For an ordinary fork, the working directory is your repo. With `--gate`, the working directory is
the temporary copy, and co:op removes the copy when the command exits.

For an isolated fork, the working directory is a private copy of your repo's commit, so
`HEAD...$COOP_REVIEW_REF` still works for comparisons. `$COOP_FORK_PATH` points to a separate copy
of the fork's committed changes. Neither path is your checkout or the agent's files. Remove both
copies when the review tool has finished, even if it returned control to your terminal earlier.

### Request changes

To send the fork's agent your feedback, rework the fork with it:

```bash
coop fork rework api "Verify the Stripe signature before parsing the body."
```

co:op adds the feedback to the task's `task.md` under `## Feedback`, quoted, with one new subtask
for it, then starts the fork's loop in the background with its saved agent and options:

```text
✓ Sent your feedback to fork api
  Task: Verify Stripe signatures, round 1
```

For a fork that is ready to merge, its newest task reopens with the feedback; `--task <id>` chooses
another of its tasks. The reviewed version stays in the fork's history and can't be merged until the
loop fixes the task and the fork's final review passes again. The task keeps its commit with the
`Coop-Task` trailer, and its fix is one more commit without it, as after a final review's reopen.
For a stopped fork with a task in progress, that task takes the feedback. A fork working on no task
gets a new project task titled `Requested changes in fork <name>: <first line>`, assigned to it
before any other loop can take it.

`coop fork rework` refuses while the fork runs or a session uses it, after the fork's branch changed
since its review (run `coop fork <name> --loop -d` to review it again first), and for a blocked
task, which takes your answer through `coop tasks unblock`.

`coop fork ls` shows the request until the fork has a new reviewed version. While the loop works on
it, the fork's state reads `working on requested changes`. Then a row says where it stands:

```text
  api · ready to merge · updated 2 minutes ago
    Agent: codex
    Branch: api
    Tasks: 1 ready to merge
    Requested changes: answered 2 minutes ago
```

The row reads `not answered` when the loop stopped before a new reviewed version, and `waiting for
your decision` when a task of the fork is blocked. `coop fork ls --json` and `coop status --json`
carry it as `requested_changes`.

## Land it

`coop fork merge <name>` rebases the fork's commits onto your current branch, then moves the branch
forward to include them, with no merge commit. The rebase runs on your computer. If you sign commits
(`commit.gpgsign=true` in your global Git config), co:op signs the merged commits with your key,
although the box created them unsigned. Afterwards, run `git push` yourself:

```bash
coop fork merge api
git push
```

If a merge commit in the fork holds a change that is in none of its other commits, such as an edit
made while resolving a conflict, the merge stops and says how to keep it.

The merge also copies the Git LFS files that the fork's commits add or change into your
checkout's `.git/lfs`, so `git lfs push` can send them. If your global Git config sets
`lfs.storage`, they go there. co:op doesn't write to an `lfs.storage` set in the project's own config,
because a box can change that file. The merge names the folder, and you copy the files there.

### Git LFS files that boxes do not get

An agent can write a Git LFS pointer to contents it never had, such as a file of another branch. The
pointer reaches your project as part of a merge, when you pull a pull request that you made from a fork, or
at once as an ordinary file edit. New boxes get that file as a pointer too, even after you fill it in your
project with `git lfs pull`.

co:op gives boxes the contents when:

- an older commit of your current branch has the same pointer, so an agent can restore a picture you deleted
- your current branch contains a commit of another local branch that already had the pointer when the agent
  wrote it, for example after you merge that branch
- a box brings the contents

For a fork's commits that you pulled, only commits that your project had when co:op made the fork, or that the
fork fetched from your project later, count.

`coop lfs` lists the files that boxes get as pointers. To give boxes the contents of one, run
`coop lfs release <file>` in a terminal and confirm it. In the desktop app, select the project, open
**Loadout → Secrets**, press **Review** next to **Hidden files**, then press **Release** twice next to the
file under **Git LFS files**. The release stays when an agent names the same contents again.

When Git cannot read a fork, for example because its agent damaged the fork's `.git` folder, co:op cannot
tell which files that fork named. Sessions still open and sync, and you can still make, rebase and merge
other forks. Until co:op can read the fork again, boxes get every Git LFS file of your project that they
don't have yet as a pointer. A new fork or shell prints the reason with the fork's name and Git's error, an
editor thread names the files that wait, and `coop lfs` shows the reason too (`waiting` in `--json`). If you
can't repair the fork, `coop fork rm <name>` ends the wait. The same happens when reading a fork takes longer
than 10 seconds. Run `coop lfs` then, which can take up to 10 minutes. Boxes can then get a file that only the unread
commits of that fork named. A running session gets the files that waited without a restart, and a fork you
made meanwhile keeps its pointers.

co:op recognizes such a file only where your project's current commit or index has the pointer. If you
copy the filled file to another name and don't commit the copy, boxes get the copy with its contents.

When a checkout meets a pointer with the right hash and a wrong size, Git LFS deletes the contents from your
project's storage. If your project has the contents, co:op therefore keeps such a pointer out: a file edit
stays in the box, and a commit or merge stops with the file's name. A fork's commits that you push and pull
yourself are not checked.

### Merge into a sparse checkout

If your project uses `git sparse-checkout`, a merge writes only the files your selection includes and
names the changed files it left out. The commits hold them all. `coop fork review`, your checks and
the merge policy still read every file. A sparse checkout in the fork changes nothing in your
project.

A box in your project can change these settings, so co:op records your selection at the first review.
If it changed since, the merge stops before it touches your files. `coop fork review <name>` in a
terminal says so, names the changed files the new selection leaves out and accepts it, so you can merge
again. Without a terminal it accepts nothing. For a
script, `coop fork review <name> --json` gives the selection's digest, and
`coop fork merge <name> --sparse-checkout <digest>` accepts exactly that one. An [isolated fork](#merging-an-isolated-fork) can't merge
into a sparse checkout.

### Files that run on your computer

Some files run a command on your computer the next time you do something routine. Before it asks,
`coop fork merge` lists the ones the fork's commits add or change, each with what runs it:

```text
Merge fork api into main
  2 commits · +88 −6

Runs on this computer
  .github/workflows/ci.yml — CI workflow
  Makefile — make
  package.json — npm scripts
  web/build.rs — cargo build

Merge these commits? [Y/n]
```

A fork with no such file has no list. `coop fork review` names the same files in its summary, and
`coop fork review --json` carries them in `attention.review`.

Review also lists files that can run when you work in the fork itself. These can include
staged scripts, later edits to those scripts and files Git ignores individually. The list skips
whole ignored folders. It leaves the committed diff, the merge decision and the count of
uncommitted files alone. An ignored file by itself still leaves the fork clean.

The desktop shows this list separately. In JSON, look for `attention.local`. If the review
reaches a limit, it says the list is partial and sets `attention.local_truncated`. For a
fuller list, run `coop secrets find --include-ignored` in the fork.

| Listed as | Files |
|---|---|
| `Git hook` | files in `.githooks/`, `.git-hooks/`, `githooks/`, `.husky/` and the folder your `core.hooksPath` names, `.pre-commit-config.yaml`, `lefthook.yml` |
| `Git filter`, `Git submodule` | `.gitattributes`, `.gitmodules` |
| `direnv` | `.envrc` |
| `make`, `just`, `task` | `Makefile`, `justfile`, `Taskfile.yml` |
| `npm scripts` | `package.json`, only when its `scripts` changed. A changed dependency is not listed, and neither is a lock file. |
| `npm`, `yarn`, `pnpm install`, `bun` | `.npmrc`, `.yarnrc.yml`, `.yarnrc`, `.pnpmfile.cjs`, `.pnpmfile.mjs`, `bunfig.toml` |
| `deno task` | `deno.json`, `deno.jsonc`, only when its `tasks` changed |
| `cargo build`, `cargo`, `rustup` | `build.rs`, `.cargo/config.toml`, `rust-toolchain.toml`, `rust-toolchain` |
| `go toolchain` | `go.mod`, `go.work`, only when its `go` or `toolchain` line changed |
| `cmake` | `CMakeLists.txt`, `CMakePresets.json`, `CMakeUserPresets.json` |
| `pip install` | `setup.py`, and `pyproject.toml` only when its `[build-system]` table changed |
| `pytest`, `tox`, `nox` | `conftest.py`, `tox.ini`, `tox.toml`, `noxfile.py` |
| `R`, `brew bundle` | `.Rprofile`, `Brewfile` |
| `mise`, `asdf or mise` | `mise.toml`, `.mise.toml`, `config.toml` in a `mise` or `.mise` folder, `.tool-versions` |
| `nix` | `flake.nix`, `shell.nix`, `default.nix` |
| `Cursor hooks`, `Cursor worktree setup` | `.cursor/hooks.json`, `.cursor/worktrees.json` |
| `dev container setup` | `.devcontainer.json`, `.devcontainer/devcontainer.json`, `.devcontainer/<name>/devcontainer.json` |
| `OpenCode plugin` | JavaScript and TypeScript files directly under `.opencode/plugins/` or `.opencode/plugin/` and changes to entry points or scripts in an immediate plugin package under `.opencode/plugins/` |
| `OpenCode command` | A Markdown command with a new or changed shell block. The shell runs when you invoke the command. Editing the surrounding prose alone adds no row. |
| `Copilot hooks` | JSON files directly in the repository's `.github/hooks/`, plus `settings.json` and `settings.local.json` in `.github/copilot/` |
| `Antigravity` | `hooks.json`, `mcp_config.json` and files in `plugins/<name>/` under `.agent/`, `.agents/`, `_agent/` or `_agents/` |
| `editor task` | `.vscode/tasks.json`, `.vscode/launch.json`, `.vscode/settings.json`, `.zed/tasks.json`, `.zed/settings.json`, `.idea/*.xml` |
| `agent session`, `agent skill`, `MCP server` | files in `.claude/`, `.codex/`, `.gemini/`, `.grok/` and `.agents/`, `opencode.json`, skills in `.agent/skills/`, `.mcp.json` and `mcp.json` |
| `image build`, `docker compose` | a `Dockerfile`, a Compose file, and the ones `.agent/project.yaml` names |
| `co:op settings` | `.agent/project.yaml`, `.agent/loop.yaml` |
| `CI workflow` | files in `.github/workflows/`, which run on the CI runners when you push |

Except for the repository's Copilot paths, the same rules apply in subfolders. For example,
`services/api/Makefile` is listed too. A deleted file is not
listed. The list does not stop a merge: [What stops a merge](#what-stops-a-merge) says which of
these files do.

### Run your checks before a merge

To run your checks before every merge, set `gate:` in
[`.agent/project.yaml`](configuration.md#project-settings-agentprojectyaml):

```yaml
# .agent/project.yaml
gate: make check
```

`COOP_GATE="make check"` overrides it on your computer. The command runs in the box on the rebased
files. If it fails, nothing is merged and your branch stays unchanged.

To see each check's result on its own, give `gate:` check names with their commands:

```yaml
# .agent/project.yaml
gate:
  lint: make lint
  test: make test
  docs: make docs-check
```

Each check runs in its own box, in the file's order. A failed check does not stop the others, so
every check reports whether it passed, how long it took and, when it failed, its exit code. The
merge goes ahead only when all of them pass, and a refused merge names the checks that failed.
Ctrl-C stops the run, and the checks after it report `not_run`. co:op always reads `gate:` from
your branch, never from the fork, so a fork cannot change its own checks.

For an ordinary merge, the checks share a private copy of the rebased fork. Each command
can use dependencies and files left by earlier commands. Changes to local Git settings
and new build output stay in that copy. If a check edits tracked files or leaves Git
mid-operation, co:op stops the merge and prints the location of the saved copy. Treat
its Git settings as untrusted. Your own edits in the original fork stay there.

co:op selects the checks from your checkout once per review or merge, before it prepares the
image. Editing `gate:` while the image builds changes the next command. With `merge --all`, the
same checks run on each rebased fork, including when the batch mixes ordinary and isolated forks.

A file marked skip-worktree or assume-unchanged can differ from your last commit without Git reporting it. When the commands in that file differ
from the committed ones, the checks still run and one line shows the committed ones:

```text
Running project checks
  Differs from the last commit, which runs: make check
  Running: make lint
```

A project that keeps `.agent/project.yaml` out of Git gets no such line.

co:op records each fork's last check run, from `coop fork review --gate` or `coop fork merge`, in
its own state folder outside the fork. `coop fork ls --json` shows it as `last_checks`. Its
`commit` is the fork's commit the checks ran on. A gated review whose rebase conflicts is recorded
too, with `state` `conflict` and each check `not_run`. When a check fails while co:op merges a fork's
ready tasks, co:op puts the fork back as it was, so that rebased commit may no longer be on a
branch.

### What stops a merge

The merge also stops when the fork's changes include something risky. Review the finding, then merge
with `--force` if you accept it. co:op flags:

- a file over 5 MiB
- a file the box hides: a secret-looking filename, or a path matched by a
  [`.coopignore`](secrets.md#your-own-paths-coopignore), including one above the project
- a `.coopignore` that the fork adds, edits, removes or renames, because that changes what future
  boxes can see
- what looks like a secret in a line the fork adds: a token format from AWS, OpenAI, Anthropic,
  GitHub, Slack and other providers, or a random-looking value assigned to a key such as `api_key`
  or `token`, even when the filename doesn't look secret
- a file that runs on your computer without you starting it, such as a Git hook, `.envrc`, editor or
  agent settings, a Compose file, a Dockerfile or CI config
- a new or changed npm install script
- a task added to or changed in your task queue

A secret your branch already has doesn't block a fork that edits the same file. Your checkout can't
have uncommitted changes to tracked files when you merge: the merge of an ordinary or isolated fork then exits `3`
and changes nothing. An untracked or Git-ignored file
stops the merge only when the fork adds a file at the same path. If co:op was killed while it wrote
the fork's files into your checkout, the next merge says so and shows the commands that finish it. Don't
commit or stash those files.

A merge takes only the branch named after the fork, and never deletes a fork that still has
uncommitted changes or commits it did not take: on another branch, under a tag, in a stash, in a worktree, or in a submodule
whose remote and whose copy in your checkout don't have them. co:op names what is left. If the
fork's commits are on no branch at all, the merge stops before it changes anything.

Review and merge put the fork's commits on a branch `review/<name>` in your repository, and it is
deleted with the fork. If you have commits of your own on a branch with that name, co:op stops and
asks you to rename it.

| Flag | What it does |
|---|---|
| `--yes`, `-y` | Confirms the merge and the deletion of the fork without asking. A non-interactive shell, such as CI or a pipe, needs it. |
| `--force` | Ordinary forks only. Merges despite the risky files. The `gate:` command still runs. An isolated fork refuses `--force`. |
| `--all` | Merges eligible forks one at a time. One question confirms every merge and deletion. See [parallel forks](loop.md#parallel-forks). |

```bash
coop fork merge api --force  # merge despite the flagged files
coop fork merge --all        # every eligible fork, one at a time
```

### How a merge completes a fork's tasks

When a fork runs a loop, the merge also completes the fork's tasks. co:op assigns each task from the
selected task queues to one fork and copies only that task into the fork, never the whole queue. The
agent works on the copy, including its state, artifacts and reviews. In your queue, the task stays
in progress until you merge the fork.

An assignment belongs to one fork generation, which lasts until you remove or recreate the fork.
After a stop or a crash, the same fork generation can resume its assigned tasks. After the final
review and signing, co:op records one merge candidate for that generation: the exact HEAD commit,
file tree and completed task assignments. Before the merge, co:op checks the candidate again,
rebases it and runs your `gate:` command. Then co:op updates your branch and completes only the
tasks recorded in the candidate. A journal lets co:op resume these steps after an interruption. A
`Coop-Task` trailer helps with consistency checks and search, but a trailer alone never completes a
task.

If the final review of a candidate finds a gap, co:op returns the affected tasks to work in the same
fork, then reviews the complete candidate again. Missing handoff records can be repaired without
another code commit. If the same finding comes back after a repair that changed no commits, or co:op
can't safely authorize a task's rework, the task waits for your decision with the finding recorded.

When a candidate's tasks don't fit one review prompt, the review runs in parts, one reviewer after
another, each with an equal share of the tasks. The findings of every part are reworked together
after the last part, and the candidate is approved only when every part passes. If the review stops
before its last part, nothing is recorded, and the next run reviews every part again.

### When forks conflict

Forks that work in parallel often change the same files, so after you merge one, the next fork's
reviewed commits can conflict with your branch. Then nothing is merged, and co:op prints the
conflicting files and the next step:

```bash
coop fork <name> --loop  # the agent rebases onto your branch
coop fork merge <name>   # after the rebased work passes review
```

Until then, `coop fork ls` shows the fork as `conflicts with your branch`. The loop runs one pass in
which the agent rebases the fork's branch onto the commit your branch is at when the pass starts.
Each attempt starts in a private checkout. A retry starts fresh, even when the last attempt
stopped in a conflict. The fork keeps its own Git settings, staging area and branch while the
agent works. If someone changes the fork during the pass, co:op keeps the resolution separate
and prints its location.

The agent keeps every commit message with its `Coop-Task` trailer, resolves the conflict, then runs
your `gate:` command and `git diff --check` on the result. co:op then checks that every task still
has exactly the commits it had. No earlier review read the rebased work, so it gets the same full
review as new work, and the reviewer gets the results of the checks the pass ran. Only that reviewed
commit can merge.

When the resolution changes a file Git or an agent can run on your computer, the loop pauses.
Run `coop approve` in the parent project or open the files review in the app. Check the fork name,
the startup files and the other paths in the update. Approval covers the whole rebase of that
fork. Run `coop fork <name> --loop` again to apply your answer. Declining keeps the fork as it was.
co:op prints the saved Git reference so you can still recover a declined resolution.
An approval cannot apply a different resolution or replace an edit made while it waited.

You can also rebase the fork yourself. No pass has reported checks on your result, so the loop first
runs one check-only pass. Its agent runs your `gate:` command and `git diff --check` on the rebased
commits and changes nothing, and the reviewer gets what the agent reports. If that pass changes the
fork, co:op stops before the review. A `gate:` command that writes to tracked files does that every
time, so have it write its output only to Git-ignored paths.

If your project tracks a file that co:op hides from boxes, such as a committed `.npmrc`, Git in the
box sees that file as modified and refuses to rebase. The loop then rebases the fork on your machine
instead, and no agent runs. Hooks and the filter, merge and diff drivers named in the fork's Git
config do not run during that rebase, and the box still cannot read the hidden file. When the rebase
applies cleanly, the loop runs the check-only pass and the full review on the result, as after your
own rebase. When it conflicts, co:op aborts it, leaves the fork unchanged, names the conflicting
files and prints the `git rebase` command for you to run and resolve, and the command that continues
it after you resolve them. Run the loop again after that.

If the loop stops before the review, run `coop fork <name> --loop` again. A finished rebase goes
to review after any remaining checks. The loop retries an interrupted private attempt. If Git
has paused a rebase in your own checkout, finish it or abort it yourself first. Aborting
discards manual conflict resolutions. Pressing Ctrl-C once during the rebase pass, the check-only pass or a review lets
that pass finish and keeps its result, and the loop stops before the next pass. Pressing Ctrl-C
again stops at once.

If the rebase leaves none of the fork's commits because your branch already has the work, there is
nothing to review or merge. Discard the fork's work with `coop fork rm <name> --force`, which
returns its tasks to the queue, and decide there what the tasks still need. If the rebase left none
because it dropped them, co:op lists the missing changes. Go back to the reviewed commit with the
command co:op prints, then run the loop again. Instead of a rebase, you can also change your branch
until the reviewed commits apply, then merge again.

### A fork with merge commits

co:op reviews and merges only a linear history: a straight line of commits with no merge commit. A
merge puts the fork's commits one by one on top of your branch, so a merge commit among them could
bring back a change that the diff the review read does not show. A fork's loop therefore refuses to
review commits that include a merge commit, and prints the `git rebase` command that makes them
linear. `coop fork ls` shows the same reason, and `coop fork merge` refuses an ordinary fork whose
reviewed commits include one. No agent runs for this rebase. After you run it, the fork's loop
checks and reviews the result like any other rebase of yours.

### When the merge doesn't match the review

A merge also checks that it merges exactly what was reviewed. When your branch has moved, the
rebased commits must make the same line changes as the reviewed commits. If they don't, for example
because your branch already has part of the change, the fork needs the same rebase and review as
after a conflict, and `coop fork ls` shows it as `changed after review`.

A rebase skips a commit whose change your branch's history already has. Git ignores whitespace in
that comparison, so the commit is also skipped when your file differs from the fork's only in
whitespace. If the skipped commit is the one a task's `Coop-Task` trailer binds, the task would have
no commit left, and no rebase or review can restore it. The merge then stops, even when the rest of
the change would merge exactly as reviewed, and the loop runs no agent for it. If a conflict came
first, the loop's rebase pass finds the skipped commit, and the loop stops the same way. You then
have two options:

- discard the fork's work with `coop fork rm <name> --force`, which returns its tasks to the queue
- remove the commit with that change from your branch's history and merge again. Reverting the
  commit is not enough, because a rebase skips a commit whose change appears anywhere in your
  branch's history since the fork started, even if a later commit undid it.

Once a merge passes this check, the refusal is cleared, even if your `gate:` command then fails.

A fork whose branch changed after its final review also shows as `changed after review`, and
`coop fork merge` refuses it. New commits on top of the reviewed commit need another review, which
the fork's loop runs. Any other branch that no longer contains the reviewed commit, such as one you
rewrote yourself while no conflict was waiting for a rebase, can neither merge nor be reviewed
again. Reset the fork's branch to the reviewed commit, which the refusal shows, or discard the
fork's work with `coop fork rm <name> --force`. If a rebase of yours is still in progress in the
fork, the reset command co:op prints aborts that rebase first, and you lose any conflict resolution
you have not committed.

### When an isolated fork conflicts

The agent's rebase works for ordinary forks only. co:op copies none of your branch's later commits
into an isolated fork, so its agent cannot rebase the fork onto your branch. When an isolated fork's
reviewed commits conflict with your branch, `coop fork ls` shows `conflicts with your branch` and
`coop fork <name> --loop` refuses to run. You have two options:

- change your branch until the fork's commits apply, then merge again
- discard the fork's work with `coop fork rm <name> --force` and start a new isolated fork from your
  current branch

The same two options apply when the reviewed commits apply but would not merge exactly the reviewed
change, for example because your branch already has part of the change, or the change of a task's
commit. As for an ordinary fork, reverting that change is not enough, and the commit must be removed
from your branch's history. `coop fork ls` then shows `changed after review`. Both states last only
while your branch is at the commit where the merge found the problem. Once you change the branch,
`coop fork ls` shows the fork as ready again, and the next merge runs the check again.

If co:op cannot tell which of an isolated fork's commits your branch already has, for example
because you rewrote your branch and it no longer has the commit the fork started from,
`coop fork ls` shows the fork as not mergeable and `coop fork merge <name>` gives the reason. Don't
cherry-pick an isolated fork's commits into your checkout, because that skips the checks co:op runs
on them. Don't redo untrusted work in an ordinary fork either. It can fetch later
commits from your project and shares its [download cache](#storage-you-share-with-the-fork).

### Shallow checkouts

A shallow checkout needs its full history before its forks can run a loop or merge. co:op reads a
fork's whole history to check its work, and a shallow clone lacks the oldest commits. A fork loop
started in a shallow checkout is refused before co:op makes the fork or takes a task. A fork that
already exists and is shallow is refused the same way and stays as it was. Without `--loop`, co:op
still creates a fork from a shallow checkout, with a warning, and refuses its merge.
`coop fork ls` shows a reviewed ordinary fork as `changed after review`.

Fetch the full history into your checkout with `git fetch --unshallow`, then start a new fork from
it. If your checkout is still shallow after that, its `origin` lacks the full history too, so start
the new fork from a full clone. If you run `coop loop` inside the fork's folder, co:op prints the
fetch with your checkout's path, `git -C <checkout> fetch --unshallow`. The old fork's commits stay
in it until you remove it. To keep one, [copy it to your branch](#copy-a-forks-commit-yourself).

co:op never prints a fetch to run inside the shallow fork. A fetch in a fork runs the programs that
the fork's Git config names for its transport, such as `remote.<name>.uploadpack`,
`core.gitProxy`, `core.askPass` and `credential.helper`, and the fork's agent writes that config.
Never delete `.git/shallow` or a line of it. The file marks where the history was cut, and Git
cannot read the history without it.

### Copy a fork's commit yourself

If a fork can't produce a merge candidate, for example because its box keeps failing a check that
your project passes, you can copy its commit to your branch yourself, then complete its task in a
terminal:

```bash
git cherry-pick <commit>
coop tasks done stripe-signatures --from-fork
```

`--from-fork` needs exactly one commit on your branch with that task's `Coop-Task` trailer, and a
stopped fork with no candidate in review or waiting to merge. If your branch already had that commit
when the fork took the task, such as a loop's commit whose completion was refused, your branch must
also have every commit the fork made since then. co:op adds the tasks the fork proposed to your
queue, completes the task with a note in its log, and releases the fork's assignment without
deleting the fork. A later merge of the fork skips each commit you copied unchanged.
