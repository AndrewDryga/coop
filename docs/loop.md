# The loop

`coop loop` works through your task queue unattended, with a fresh agent for each task. When the
queue is empty, or only tasks reserved by other agents remain, a reviewer checks the work this run
completed and reopens anything unfinished. Tasks that need your decision wait for you. Start with
the [overview](https://coop.dryga.com/docs.html#loop), or use this page for the details.

```bash
coop init                 # scaffold AGENTS.md, the .agent/ working folder, and the hooks
coop tasks add "..."      # add a task (a folder under .agent/tasks/00_todo/)
coop loop claude          # a fresh agent per task, then the final review
coop loop codex           # or gemini, grok, or a preset
```

A task is a folder under `.agent/tasks/` with a `task.md`, and the agent knows only what that file
says. The task's state is the directory that holds it: `00_todo/`, `10_in_progress/`,
`50_blocked/` or `99_done/`. The numeric prefix sorts `ls` in lifecycle order, and `coop tasks`
shows the states without it.

Before starting an agent, the loop claims the next task in `00_todo/` on the host, or resumes one
left in `10_in_progress/`. The agent starts with an empty context window and works only on that
task. This page calls that agent the task's worker. Tasks run in folder order, and `priority: high` or `priority: low` in a task's frontmatter
moves it ahead or back.

Start the loop with an agent (`claude`, `codex`, `gemini` or `grok`) or a preset that defines the
lead agent. To run a custom command for each task, set `work.command` in `.agent/loop.yaml`. That
command replaces the whole iteration command and turns off every other step: the queue check
before work (preflight), the review after each task, the final review and the optional pass after
it (verify). Pass an agent or preset anyway: the box starts with that agent's
account and network settings.

When the agent reaches a rate or usage limit, the loop switches to the next configured target. If
every target is limited, the loop waits with a countdown until one can run, then retries the same
task. A rate limit doesn't count as a failed attempt.

When a task needs your decision, the agent blocks it and writes the question, the options and its
recommendation in the task's `decision.md`. The loop continues with the other tasks. Answer the
questions with `coop tasks decisions -i`.

You can also answer a blocked task in an interactive editor or terminal session. The agent calls
`tasks_unblock` with the task ID and your answer, and co:op saves the answer in `decision.md` and
returns the task to todo. A task assigned to a fork, reopened by the review, or committed before
its worker blocked it takes its answer only on the host, with `coop tasks unblock <id> "<answer>"`.
For a committed task, the command shows the commit, and the next worker can close the task without
a new commit.

Add `--preflight` to check the queue before work starts. This pass returns blocked tasks to todo
when their `decision.md` has an answer, and releases claims held by processes that have exited.
Preflight does no task work, makes no commits, and leaves tasks you moved to the backlog with
`coop tasks park` there. It is off by default.

A todo task can wait for another task, for a time or for a host session. The loop and forks skip
the task until then, and `coop tasks ls` shows what it waits for.

To make a task wait for another one, add `waits_on: <task-id>` to its `task.md` frontmatter. The
ID is the other task's folder name. An agent does the same for its own task with `tasks_wait`,
which returns the task to `00_todo/`. The loop works the task once the other one is in `99_done/`.
If the other task is missing or blocked, the loop blocks the waiting task too, with a decision
that says why. If a commit lands after the agent returned the task, the loop refuses the wait and
stops, unless the commit carries another task's `Coop-Task` trailer. The task goes back to
`10_in_progress/` with the commit kept.

To make a task wait for a time, such as the end of a dependency's cooldown, add
`not_before: 2026-12-01T14:08:00Z` (an RFC 3339 time) to its frontmatter, or create the task with
`coop tasks add --not-before <time>`. Until that time, `coop tasks claim` and the in-box
`tasks_claim` refuse the task, and `coop tasks ls` shows when it can start. After that time the
task is ordinary todo work, and the line can stay. To start the task sooner, change or delete the
line. When only such tasks are left, the loop says when the next one can start and goes on to its
final review.

A task whose next step needs access that only the host has waits for a host session. The task
stays in `00_todo/` or `10_in_progress/`, with a one-line reason in its `task.md` frontmatter:

```yaml
needs_host: "Approve the editor request in the host Docker session"
```

`coop tasks watch` shows the reason too, and an interactive box's `tasks_claim` refuses the task.
`coop tasks claim <id>` on the host still works. A run that stops because only such tasks remain
exits `1`, and its final report gives the reason and says to continue in a host session.

A worker in a box records the reason with `tasks_update_state`, after saving the changes it
prepared and its evidence, the checks still pending in `state.md`, and the next action. The worker
should also keep a patch of the task's changes in `artifacts/`, with its base revision and changed
paths, and leave unrelated edits in the checkout unchanged. The worker then stops, without
completing the task or blocking it for a decision. Continue the task in a host session. Only the
host removes `needs_host` from `task.md`, once the task can run in a box again.

A fork keeps its assignment and its prepared changes. Run the host check in the fork's workspace and record
the results in the fork's copy of the task folder, then remove `needs_host` from both the
project's `task.md` and the fork's copy. Notes added only to the project's copy don't reach the
fork's. A newer reason in the fork's copy stays when you remove only the project's line.

## Exit codes

A cron job or CI can act on the loop's exit code without parsing its output:

| Exit code | Meaning |
|---|---|
| `0` | The final review passed, and verify if it is enabled. Also a successful `--max-tasks` pause before the final review. |
| `1` | A failure, an unverified final pass, or work still left to do. A preset or `.agent/loop.yaml` that fails to load also exits `1`. |
| `2` | A usage error, such as an unknown option, target or preset. |
| `3` | Nothing else can run and a task is blocked for your decision, including one the review reopened in every round up to the limit. Answer with `coop tasks decisions -i`, then run the loop again. |
| `130` | The run was interrupted before the final verdict. |

After a `--max-tasks` pause, the completed work still needs its final review. Run the same command
without the limit to finish it. A run that leaves only tasks waiting for their `not_before` time
exits `0`, because those tasks aren't work left to do.

When other agents hold every remaining task, the loop runs the final review, and verify if
enabled, for the tasks this run completed. The loop works only on tasks that review reopens, lists
the held tasks in its report, and stops without waiting for them or taking them over. The exit
code covers that review alone: `0` when it passed, `1` when it failed or a reopened task is
unfinished, and `3` when a reviewed task is blocked. A run that completed no tasks exits `1`.

When a loop stops before its final review, `coop tasks` says so under its listing and prints the
command that finishes the review. `coop tasks watch --json` lists the waiting tasks under
`pending_reviews`.

To finish that review without starting other tasks, add `--review-only`, as in
`coop loop claude --review-only`. The loop runs the review as usual, works the tasks it reopens,
and stops. Preflight doesn't run. The exit code covers the review alone: `0` when it passed or no
review was pending, `1` when it failed or a reopened task is unfinished, and `3` when one of its
tasks waits for your decision. `--review-only` can't be combined with `--max-tasks`. With
`--review-task <id>`, the loop reviews those tasks and stops.

If several earlier runs left reviews, `coop loop` and `coop loop --review-only` take the oldest
review that has tasks ready, with the review settings of the run that left it. Both stop after
that review while other reviews remain, and print the command that continues with the next one.
Blocked tasks in the other reviews are listed separately, with `coop tasks decisions -i` to answer
them, and don't change the exit code.

A resumed review finds each task's commit by its `Coop-Task: <id>` trailer, among the commits made
since the run started. You can sign those commits between runs. If a commit that an earlier review
saw has changed, including a repair commit at the tip of the branch, co:op reviews the task again.
If co:op finds no matching commit, or an extra commit with the trailer that you didn't approve, it
stops before the review and lists the task and commits. A repair with the trailer that you
accepted with `coop tasks unblock` is reviewed together with the original commit.

The review reads only a straight line of commits. If a merge commit is among them, such as
upstream work merged while the loop was stopped, co:op can't tell whether the merge hides work
from the review. co:op drops that review, blocks the task for your decision and continues. Check
the work, including the commits the merge added, then close the task with
`coop tasks done <id> --force`. If you unblock the task instead, the loop works it again, but its
next review covers the same history, so the task returns to you while that merge is in it.

### Task locks and claims

While an agent works on a task, co:op holds a lock on the host under
`~/.local/state/coop/task-leases/`, so another loop skips that task and works on a different one.
`coop tasks watch` shows how long the task has been worked, how long its heartbeat has been quiet,
that its loop waits for a usage limit to reset, or that its worker is gone or you stopped it.

A quiet heartbeat can point to a stalled worker, but it doesn't release the task. A loop takes the
task over when the operating system releases the lock, never because a timeout has passed. A loop
also resumes an in-progress task that no running co:op process has locked.

`coop tasks claim <id>` records you as the owner and exits, without holding a lock. The loop skips
your task and shows the owner and the `coop tasks release <id>` command. Your claim never expires:
only `release`, `block`, `unblock` or `done` clears it. An agent's claim over it, on the host or
in a box, is refused with a message that says you hold the task.

`coop tasks claim <id> --force` takes over a person's claim, or the claim of another running
process. In the second case, co:op ends that process's `coop tasks lease`. From then on that
process can't complete, block, release or lease the task, on the host or in a box, and can claim
it back only with `--force`.

Stop every running co:op process, such as `coop loop`, before a major-version upgrade. Processes
from different major versions can't share a task queue.

### Completion records

When a task completes, co:op stores a small receipt in the host's persistent task lock file, so
other loops can recognize the completed folder without trusting task metadata the agent can edit.

Before starting a box that can write, including a review box, co:op also records a fingerprint of
each done folder in a host-only journal. If co:op crashes, the next loop uses the journal to undo
any completion that had no authorized owner. Tasks completed outside a supervised box remain part
of the ordinary task history.

To check a completed task, co:op reads the Git history reachable from the branch. The read stops
at 100,000 commits or 128 MB of commit data, so that a planted history can't use up the host's
memory. In a larger repository the loop refuses every completion. A shallow clone lacks the oldest
commits, so the loop refuses to start in one, before any agent runs. Fetch the full history first
with `git fetch --unshallow`.

### Sweeps and commit hooks

The `/sweep` skill has a `Stop` hook that keeps a sweep running while tasks remain, and doesn't
hold other sessions open. `coop init` sets the hook up in new projects. A repo set up by an older
co:op needs [a manual update](../MIGRATING.md#the-sweep-stop-hook-in-older-repos).

`coop init` also installs a fast format check for commits. Claude gets it as a Claude hook. For
other committers, `coop init` writes a Git hook at `.githooks/pre-commit` and sets
`core.hooksPath`, so the check also runs for Codex and a plain `git commit`. Gemini CLI turns Git
hooks off for its commands, so its commits skip the check. Git tracks the hook files, but
`core.hooksPath` is local, so run `coop init` in each new clone to enable them there. To skip the
check for one commit, use `git commit --no-verify`.

The tracked `.githooks/prepare-commit-msg` hook calls co:op's box-attribution hook when a box
mounts it, and does nothing on a normal host.

`coop init` leaves an existing custom `core.hooksPath` unchanged. Copy both tracked hooks into
your active hook directory, or have your existing hooks call them. If you already have a
`prepare-commit-msg`, keep your file and copy into it the tracked hook's call to the co:op hook.

## Final review

The final review checks each task the run completed:

- every acceptance criterion and subtask is met
- the change follows `AGENTS.md` and `.agent/kb/rules`, and adds nothing the task didn't ask for
- the failure path is tested
- no debug code or stray files remain, and the docs and the CHANGELOG are updated
- the task has one commit with its trailer and a final `state.md`

The reviewer reopens a task that falls short. The loop then works the queue and reviews again,
until nothing is reopened or the round limit is reached. At the limit, co:op blocks that task for
your decision and doesn't report it as done.

The limit is half the number of tasks worked, rounded down, but at least 3 and at most
`signoff.rounds`, which defaults to `5` and must be 1 or more. A value below 3 lowers the limit to
that value.

Each worker runs the checks your project requires for its own task and records them in the task's
`state.md`, which co:op finalizes before the review. The reviewer inspects the code and test
coverage, and relies on that record instead of running the checks again. If a check is missing,
failed or outdated, the reviewer reopens the task and tells the worker what to check.

If your project runs its full checks once at the end of a batch, say so in `AGENTS.md` and in
`signoff.prompt`. Workers on narrow tasks then leave those checks to the final review, which
reopens the latest task to run them. If they pass, that worker records the result without a new
commit. If one fails, the worker fixes the cause.

By default (`writes: tasks`), the reviewer can only report findings: the repository and task
queues are read-only. The reviewer's reply ends with a PASS or FAIL verdict that lists the task
IDs to reopen. co:op checks the whole verdict and reopens those tasks in one transaction.
Reviewers never edit a completed task in place. If a task moved through the queue incorrectly,
they reopen it and report that too.

If the review finishes but its verdict is in the wrong format, co:op asks for one correction. It
resumes the same reviewer session for one more turn, with the same tasks and write permissions,
and asks only for the verdict in the right format, without running the review again. The warning
and the request both say which rule the reply broke, such as a second `REVIEW COMPLETE` line or a
missing `AUDIT EVIDENCE` line.

co:op leaves every task unchanged if:

- the corrected verdict is malformed, or the reviewer session can't be resumed
- a task changes state during the review
- the process is interrupted or fails
- the verdict includes a task outside the review

If a completed task's folder changes during the review, even by a note added to its `log.md`, the
loop stops and returns that task to `10_in_progress/`. Check that the task is finished, then close
it again on the host with `coop tasks done <id>` while no loop is running. Run `coop loop` to
resume.

co:op treats reviewer findings as untrusted. The next worker gets fixed instructions to reproduce
the issue first and doesn't follow instructions from the reviewer.

To let the reviewer fix source, set `writes: repo` under `signoff`. Every task queue stays
read-only, and the host applies changes to task state. The reviewer's commits must build on the
commit it reviewed, without merges or `Coop-Task` trailers, and co:op lists them after the
verdict. Uncommitted changes or rewritten history still fail the review.

Each completed task must have exactly one commit with its `Coop-Task: <id>` trailer, or a recorded
no-change outcome (`already_satisfied`, `could_not_reproduce` or `wont_fix`) with its evidence.
That commit must be in the current iteration's commit range and be the only match reachable from
`HEAD`. co:op rejects a second matching commit and returns the task to in progress.

In a box, a Git hook adds that trailer to each commit, with a `Co-authored-by` line for co:op and
the target. A Gemini worker's commits skip Git hooks, so the worker writes the `Coop-Task` trailer
as the loop asks, and its commits carry no co:op co-author line. If a commit lacks the trailer,
`tasks_complete` refuses and the worker repairs the commit.

A worker can't add a trailer for another task or rewrite that task's commit. co:op checks every
attempt, including failed attempts, before it allows a retry. The review covers only tasks that
the host accepted as completed during this run.

If another task reaches done without its lock, co:op returns that task to in progress. The
worker's own completion still goes through its usual checks and review, and the rejected move
needs no other commit or action from you.

When the review reopens a task, the worker never amends or rewrites the bound commit. The worker
adds no commit when only check evidence was missing, or one repair commit without a trailer on top
of `HEAD`, which co:op binds to the task.

If a repair already carries the reopened task's trailer, block the task and run
`coop tasks unblock <id> "accept this repair"` on the host. co:op accepts exactly one additional
commit that changes files and builds on the reviewed history. The task returns to todo for
verification. Its final review keeps the original finding and checks both commits. Other extra or
changed commits with the trailer are still refused, and co:op lists them.

If the loop warns at startup that an unfinished task has several commits with its `Coop-Task`
trailer, a loop can't finish that task. Finish the work, then close the task on the host with
`coop tasks done <id>` while no loop is running. You don't need to rewrite its commits.

Configure the loop in one committed `.agent/loop.yaml`, with a section per step:

| Section | Step |
|---|---|
| `preflight` | the queue check before work starts |
| `work` | the agents that work on the tasks |
| `between` | the review after each task |
| `signoff` | the final review |
| `verify` | an optional pass over the affected features after the final review |

```yaml
# .agent/loop.yaml
work:
  agent: [claude:sonnet]
signoff:
  agent: [claude:opus]
  prompt: |
    Check that user-visible changes are described in the changelog.
```

Set `agent:` for `work`, `between`, `signoff` or `verify` to choose that step's models. Each
takes a list of targets (`<agent>[:<model>][/<effort>][@<account>]`) or presets, tried in order at a
usage limit. A preset runs its lead targets at its place in the list. An entry that is neither
stops the loop before it starts, with the step in the message. Without `agent:`, `signoff` uses
the work agent, and `between` and `verify` use the `signoff` agent. In the example, a stronger
model reviews work done by a cheaper one.

Every step except `work` also accepts a `prompt:`:

- `signoff.prompt` adds checks to the final review, such as a CHANGELOG entry or regenerated
  docs. co:op reopens a task that fails one, as it does for a built-in check.
- `preflight.prompt` adds an agent pass to co:op's host-side preflight.
- `between.prompt` sets the review after each completed task, which can reopen the task. It is
  required when `between` is enabled.
- `verify.prompt` sets the pass after the final review. It is required when `verify` is enabled.

The review after each task is off until you set `between.enabled` and a prompt. A task that
changes a file defining the gate is always reviewed before the next task starts, with the
`between` agent and prompt if set, or else the `signoff` agent and a built-in prompt.

The files that define the gate are `Makefile`, `GNUmakefile`, `.github/workflows/`,
`.claude/hooks/`, the Claude settings files, the sweep skill, `queue-guard.sh`,
`.agent/project.yaml` and `.agent/loop.yaml`. If your gate also depends on wrapper scripts or
ordinary source files, list their exact repo-relative paths under `gate_sources:` in
`.agent/project.yaml`:

```yaml
gate_sources: [run, tools/internal/devtool/gates.go]
```

The loop uses the list it read at startup, so a task can't avoid the review by editing the list.
Restart the loop to apply a change to it.

If Git can't tell co:op which files a task changed, the loop stops, because the task may have
changed the gate. Run the command the loop prints to review that task before other work. The
final review also stops if co:op can't read the run's changes.

The same file holds `signoff.rounds`, `preflight.enabled`, `between.enabled`, `verify.enabled`,
`work.command` and `mcp: false`, which runs every step without the shared MCP servers (`--no-mcp`
does that for one run). Every field is optional, and without the file co:op uses its built-in
defaults. `coop init` writes a starter file with every setting commented out.

## The .agent/ folder

`coop init` creates an `.agent/` folder that holds the task queue, the project's settings and the
knowledge your agents share. Every agent reads it when it starts and after its conversation is
compacted. Git ignores the task queue and other local state, and tracks the knowledge and rules
(`kb/`, including `kb/rules/`), workflows (`skills/`, `presets/`), fallback Claude settings
(`claude/`), `project.yaml`, `loop.yaml`, `compose.yml`, `Dockerfile` and `tasks/README.md`.

| Path | What it's for |
|---|---|
| `tasks/` | The task queue, one folder per task. A task folder holds `task.md` and, as needed, `spec.md`, `log.md`, `state.md` and `decision.md`. `coop tasks` moves the folder between states. |
| the backlog | Work for later, as task folders in `tasks/xx_backlog/` (`coop backlog`). The loop and the sweep `Stop` hook skip them. `coop backlog promote <id>` moves one into `tasks/00_todo/` when it is ready. |
| `kb/` | Committed notes on subsystems, how they interact, and problems that are hard to spot from the code alone. |
| `kb/rules/` | Committed rules that tell agents how to work in the project. Corrections become rules here. |
| `claude/` | Fallback user-level Claude settings and hooks, for repos with no matching files in the project's `.claude/`. Committed. |
| `project.yaml` | Committed project settings: [`subprojects:`](#monorepos), [`serve:` ports](box.md#dev-servers-in-your-browser), the box policy (`box:`), the merge `gate:`, and extra `gate_sources:` to review when changed. `box:` sets the network mode (`egress:`), [`egress_rules:`](networking.md), resource limits and `auto_up`/`network`. Explicit `COOP_*` environment or config settings override `box:` and `gate:`. The file can tighten security settings but can't loosen them: `egress:` can require `filtered` or `offline`, but `open` needs your approval through `coop approve`, and the file can't set `no_new_privileges`. |

On a fresh setup, `coop init` also installs workflow skills into `.agent/skills/` and links the
selected agents to that folder:

| Skill | What it's for |
|---|---|
| `/spec` | writing a spec for a multi-file change |
| `/work` | carrying out that change step by step against the gate |
| `/sweep` | working through every task in `.agent/tasks/` |
| `/investigate` | finding the root cause of a failure |
| `/verify-api` | confirming that a function, option or flag exists before calling it |
| `/review-board` | a thorough review from several viewpoints before merging |

Edit them freely: `coop init` won't overwrite a skill you've changed. If the project already has a
real `.claude/skills/`, `coop init` leaves it unchanged and links the other selected agents to it.

## Monorepos

When one repo holds several components, each with its own work, list them once in the top-level
`.agent/project.yaml`:

```yaml
# .agent/project.yaml — committed with the repo
subprojects: [runner, packs, portal, mcp]
```

co:op then reads every member's `.agent/tasks`:

- `coop tasks` lists them under a header for each queue
- one `coop loop` works through them all
- `coop prompt` counts across them
- commands that take a task ID (`claim`, `done` and the rest) find the task in whichever queue
  holds it

Each member keeps a queue for its own work, and the root queue holds changes that span members.
`COOP_TASKS` or `--tasks` replaces this list of queues.

Run `coop init` at the root to find the members and write `project.yaml`. `coop init` looks for
folders with an `.agent/` folder at any depth, skips hidden and build folders, and creates a task
queue for each member. Members share the root's `AGENTS.md`, `.agent/skills/`, `.agent/kb/` and
box. A member can also commit its own `.agent/kb/rules/`.

A script that needs the queue paths, such as the sweep's queue guard, gets them from
`coop tasks queues`. `coop tasks queues --held` prints the in-progress task folders that a fork, a
running loop or another live agent holds, which a sweep must skip. `coop tasks queues --waiting`
prints the todo task folders that can't start yet, because they wait for another task or for their
`not_before` time.

## Parallel forks

To finish a queue sooner, run several loops at once, each unattended in its own [fork](forks.md).
They all take tasks from the same queue in your project, called the canonical queue, and the host
assigns each task to one fork:

```bash
coop fork perf codex  --loop -d # each fork takes a different task
coop fork deps gemini --loop -d
coop fork docs claude --loop -d

coop tasks watch                # the queue, and the task each fork works on
coop fork ls                    # each fork's state, task, diff and cost
coop fork logs -f               # follow every fork's log at once
coop fork stop perf             # stop one fork's loop
```

`-d` (`--detach`) runs the loop in the background and saves its output in a private log. Read the
log with `coop fork logs <name>`. A restarted loop appends to the same log, after a line that says
it started again. Recreating the fork starts a new log. When a fork finishes its available work,
review and [land it](forks.md#land-it) as you would a pull request, then `git push`. Add more
agents only while you can keep up with reviewing their work.

Give forks that run at the same time different accounts, so they don't compete for the same
subscription limits. A preset can define a fallback list across providers and accounts.

`coop fork merge --all` merges the forks one at a time. co:op rebases each fork onto the result of
the previous merge and runs the configured gate again (`gate:` in `.agent/project.yaml`, or
`COOP_GATE`). The command stops at the first conflict or failed gate and leaves the remaining
forks unchanged.

A fork loop takes its tasks from the same queues as `coop loop`: the queues in `COOP_TASKS` if it
is set, or else the repo's `.agent/tasks` followed by each [monorepo](#monorepos) member's queue,
in `project.yaml` order. `--tasks <path>` chooses a queue. Repeat it for more, and the fork takes
them in the order you give them. `--tasks` selects an existing queue and doesn't divide it, so use
separate queues only for parts of the project that already have their own work.

Only a fork's `--tasks` can be an absolute path outside the project. The fork uses that queue in
place, without copying it or changing its path. `COOP_TASKS` accepts only queues inside the
project, and `coop loop`, `coop tasks` and `coop backlog` refuse to run in a folder outside a Git
repository.

A fork receives only its assigned task, under `.coop/task-executions/`. Restarting the same fork
resumes that task, and another fork can't claim it. A fork recreated under the same name is a new
generation.

Agents that run at the same time also run their full gates at the same time, which can overload
the host until tests time out. To limit that, tell your agents to run the full gate as
`coop-gate-slot make check`, or put `coop-gate-slot` in front of your own gate command. Every box
has this helper. A project and its forks run at most two gates at once. A third gate prints
`Waiting for another gate to finish` and starts when a slot is free, so its timeouts count only
from then. Isolated forks share two slots of their own, and a gate you run on the host takes none.
The `coop fork merge` gate takes a slot too. A gate started inside another gate runs in the outer
gate's slot, so a `gate:` command that already starts with `coop-gate-slot` doesn't wait for a
second slot. On Docker and OrbStack, a project's boxes share the slots through the project's
`~/.cache` volume. Apple container runs each box in its own VM, and slot sharing hasn't been
tested there, so don't rely on the limit.

On Docker, a gate under `coop-gate-slot` also keeps its temp files in memory. A box's `/tmp` is on
the runtime's disk, where `fsync` can take several times as long as on the host, and Go tests
write and sync many small files. If the gate has no `TMPDIR`, the helper creates a folder for it
in `/tmp/coop-gate`, which is held in memory, and sets `TMPDIR` and `GOTMPDIR` to that folder for
the gate command only. The helper removes the folder when the gate ends. A gate that already has a
`TMPDIR` keeps it. The agent and the rest of `/tmp` are unchanged. `/tmp/coop-gate` can hold a
quarter of the box's memory limit (`COOP_MEMORY`), but at least 512 MB, and 4 GB in a box with no
limit. A gate that writes more fails with `no space left on device`, and its files count against
the box's memory. A killed gate leaves its folder, and the next gate removes folders more than
four hours old.

A stale or crashed worker shows as `cleanup needed` in `coop fork ls`, and as `cleanup` with
`--json`. Run `coop fork stop <name>` to clean it up. If co:op started the worker on another
operating system, such as a Linux container that shares the folder, the listing says so. Stop that
worker on the system where it started, because co:op can't check it from here.

`stop` removes only that fork's containers, even if another repository has a fork with the same
name. Running it twice is safe.

Remove an unused fork with `coop fork rm <name>`. `--yes` skips the confirmation prompt.
`--force` may stop a detached worker and discard uncommitted or unmerged Git work, the reviewed
commits and proposed tasks. `--force` also returns the fork's assigned tasks to their
original queue.
