# The loop

`coop loop` works through your task queue unattended, with a fresh agent for each task. When the
queue is empty, or only tasks reserved by other agents remain, a reviewer checks the work this run
completed and reopens anything unfinished. Tasks that need your decision wait for you. Start with
the [overview](https://coop.dryga.com/docs.html#loop), or use this page for the details.

```bash
coop init                 # AGENTS.md, the .agent/ folder and hooks
coop tasks add "..."      # a task folder in .agent/tasks/00_todo/
coop loop claude          # a fresh agent per task, then a review
coop loop codex           # or antigravity, grok, or a preset
```

## Tasks

A task is a folder under `.agent/tasks/` with a `task.md`, and the agent knows only what that file
says. Write the problem, what counts as done and the plan when you add it:

```bash
coop tasks add "Fix login retries" \
  --context "An expired session retries forever." \
  --acceptance "An expired session returns to sign-in." \
  --approach "Stop retrying after an authentication failure." \
  --subtask "Test an expired session."
```

That creates `.agent/tasks/00_todo/2026-12-01-fix-login-retries/task.md`:

```markdown
---
id: 2026-12-01-fix-login-retries
title: Fix login retries
labels: []
updated: 2026-12-01T22:38:28-06:00
---

# Fix login retries

**Context:** An expired session retries forever.

**Acceptance criteria:** An expired session returns to sign-in.

**Approach:** Stop retrying after an authentication failure.

## Subtasks

- [ ] Test an expired session.
```

The folder's name is the task ID. Most commands accept a unique part of it, such as `login-retries`.
The task's state is the directory that holds it:

| Directory | State |
|---|---|
| `00_todo/` | ready for an agent |
| `10_in_progress/` | being worked on |
| `50_blocked/` | waiting for your decision |
| `99_done/` | completed and archived |

The numeric prefix sorts `ls` in lifecycle order, and `coop tasks` shows the states without it.

Built-in loop workers and interactive terminal and editor sessions see a read-only queue.
Use the task tools to update notes and the checklist. After assignment or `tasks_claim`,
the agent can save files in the task’s `tmp/`, `screenshots/` and `artifacts/` folders.
Each claim gets its own private copy, even when an editor works on several tasks.

Finish writing before completing, releasing, blocking or handing work back to the host.
co:op saves changes when the task moves or the box stops. If you edited the same file,
co:op keeps your version and reports where to recover the agent’s copy. Use `tasks_get`
to read the latest notes.

Tasks run in folder order. To move a task ahead or back, add `priority: high` or `priority: low`
to its frontmatter, or run `coop tasks edit <id> --priority high`.

`coop tasks add "<title>"` without the other flags creates the task with the template's `<…>`
text in each section. If nobody writes that task, `coop tasks done <id>` closes it as it is and
notes in its `log.md` that it was never written. Once the task has a real checklist item, a filled
`state.md` or a commit with its trailer, `coop tasks done` needs every checklist item checked.

## Run the loop

Before starting an agent, the loop claims the next task in `00_todo/` on the host, or resumes one
left in `10_in_progress/`. The agent starts with an empty context window and works only on that
task. This page calls that agent the task's worker.

Start the loop with an agent (`claude`, `codex`, `antigravity` or `grok`) or a preset that defines the
lead agent:

```bash
coop loop claude                # the queue, then the final review
coop loop frontier              # a preset's lead and its roles
coop loop codex --max-tasks 3   # stop before the final review
coop loop claude --preflight    # first unblock answered tasks
```

| Option | What it does |
|---|---|
| `--max-tasks <n>` | Pauses after `n` tasks finish or become blocked, before the final review. |
| `--task <id>` | Works only the task with this full ID, then pauses as `--max-tasks` does. Repeat it for more; they run in the order given. The task must be in Todo or In progress. A final review an earlier run left pending is finished first. Can't be combined with `--max-tasks` or `--review-only`. |
| `--preflight` | Before work starts, returns blocked tasks whose `decision.md` has an answer to todo, and releases claims held by processes that have exited. It does no task work, makes no commits, and leaves tasks you parked with `coop tasks park` in the backlog. |
| `--no-preflight` | Skips that check when `loop.yaml` turns it on. |
| `--review-only` | Finishes a final review an earlier run left pending, then stops. See [exit codes](#exit-codes). |
| `--reread-prompts` | Uses the `signoff.prompt` or `verify.prompt` in `loop.yaml` for this run when the one a pending final review stored is too long for a box. Needs a terminal. See [final review](#final-review). |
| `--review-task <id>` | Adds a completed task to the final review. Repeat it for more. |
| `--tasks <path>` | Works this queue in place of the default ones. Repeat it for more. |
| `--peer <target>` | Starts a read-only peer the lead can ask. See [second opinions](agents.md#second-opinions). |
| `--no-mcp` | Runs without your MCP servers. |
| `--debug-on-fail` | Opens a shell in the box after a failure, in a terminal, and retries when you exit. |
| `-d`, `--detach` | Runs the loop in the background. See [background loops](#run-the-loop-in-the-background). |

The network options (`--egress`, `--allow-domain`, `--egress-rules`) work as for any run. See
[networking](networking.md).

When the agent reaches a rate or usage limit, the loop switches to the next configured target. If
every target is limited, the loop waits with a countdown until one can run, then retries the same
task. A rate limit doesn't count as a failed attempt.

After any other failed attempt, such as one during a network outage, the loop waits and tries again:
10 seconds after the first failure, then 1, 5 and 15 minutes. The fifth failure since the last
success ends the run.

To run a custom command for each task, set `work.command` in `.agent/loop.yaml`. That command
replaces the whole iteration command and turns off every other step: preflight, the review after
each task, the final review and verify. Pass an agent or preset anyway: the box starts with that
agent's account and network settings.

### Run the loop in the background

`-d` starts the loop without a terminal and returns at once. The command first makes the checks a
loop start makes, so a refusal still prints where you typed it.

```bash
coop loop claude --task 2026-12-01-fix-login-retries -d
coop loop logs --follow   # its output; without --follow, what it printed so far
coop loop stop            # stops it at once, removing its box first
```

The log keeps every run. `--follow` starts at the latest run; `--follow --all` starts at the first.

`coop loop logs --task <id>` prints only the attempts of that task: each one's banner, the agent's
output and its result. It takes a whole task ID and skips other tasks' attempts and the reviews.
With `--follow`, it keeps printing each new attempt of that task while the loop runs.

A background loop never asks for input. When something needs you, such as network access or build
files to approve, the loop stops and says why in its log. `coop status --json` shows the loop in
its `loop` field: `running` while it works, and `exit_code` and `error` once it ended. Its boxes are
listed in `runs`, with their task and stage, as a foreground loop's are. `coop stop <id>` stops
one box listed there, of a loop or of any other kind. One loop runs per
checkout, so a second start, in the background or not, is refused while one runs. `--debug-on-fail`
needs a terminal and can't be combined with `-d`.

### When a task needs your decision

When the worker can't continue without you, it blocks the task with a question, the options and
its recommendation, and the loop continues with the other tasks. The task moves to `50_blocked/`
with a `decision.md`:

```markdown
# Decision: Ask for the password again after a session expires?

**Blocks:** this task (2026-12-01-fix-login-retries).

**Why it is blocked:** Expired and revoked sessions look the same.

**Options:**

- **A.** Always ask: simplest, one more prompt.
- **B.** Refresh first, ask if that fails: fewer prompts.

**Recommendation:** B. Mobile users time out often.

---

**Resolution:** <!-- Human: write your answer here, or use coop tasks unblock. -->
```

Answer every waiting question in turn, or one task directly:

```bash
coop tasks decisions -i
coop tasks unblock login-retries "B — refresh first, then ask."
```

co:op saves your answer in `decision.md` and returns the task to todo for the next worker. It also
notes the answer outside the project, where no box can write, and the next worker's prompt gives it
as your answer. When you paste several lines into one answer, co:op saves them together
and checks the entire answer. The desktop app labels earlier answers so you can tell yours
from those relayed by a session or read only from the file.

You can also type the answer on the `**Resolution:**` line yourself: the next `coop loop` returns
the task to todo. A box can write that file too, so co:op cannot tell who wrote such an answer. The
loop prints `Answer read from decision.md; not given through coop tasks unblock` for the task, and
the worker sees the answer as an unconfirmed suggestion. It cannot grant permission to expand
the task, mark it complete, push a branch, tag a commit or publish a release. If you need to
confirm a handwritten answer, run the command with no answer.

```bash
coop tasks unblock login-retries
```

co:op records the answers `decision.md` holds as yours and prints each one, so you see what you
confirmed. A blocked task also returns to todo; a task already in todo or in progress stays where
it is. An answer is unconfirmed again when its question or its text in `decision.md` changes later,
and when the task blocks again.

Each move
into or out of `50_blocked/` adds a line with the time to the task's `log.md`, such as
`Blocked at 2026-12-01T14:08:00Z on question 1`, and `coop status --json` lists these periods in
`blocked_periods`.

A task can wait on several independent questions. Each is its own `# Decision:` section with its
own `**Resolution:**` line in the one `decision.md`, and the task returns to todo only once every
question has an answer. `coop tasks unblock <id> "<answer>"` answers the first open question, and
`--question <n>` answers question `n`. While a question is open, an answer another question already
holds needs `--question`, since it may be a retry or the answer to the open one:

```bash
coop tasks unblock login-retries --question 2 "Keep the old tokens for a week."
```

You can also answer in an interactive editor or terminal session: the agent calls `tasks_unblock`
with the task ID and your answer. The next worker's prompt says that session passed the answer on,
and quotes it the same way, until you confirm it with `coop tasks unblock <id>`.
These tasks take their answer only from
`coop tasks unblock` on the host:

- a task assigned to a fork
- a task the final review reopened
- a task the worker committed before it blocked it. The command shows that commit, and the next
  worker can close the task without a new commit.

### Tasks that wait

A todo task can wait for another task, for a time or for a host session. Add one line to its
frontmatter:

| Frontmatter line | The task waits until |
|---|---|
| `waits_on: 2026-12-01-fix-login-retries` | that task is in `99_done/` |
| `not_before: 2026-12-10T09:00:00Z` | that time (RFC 3339) |
| `needs_host: "Approve the editor request in the host Docker session"` | a person continues it in a host session |

The loop and forks skip the task until then, and `coop tasks ls` shows what it waits for:

```text
TODO · 3
  Fix login retries
    0/1 subtasks
    2026-12-01-fix-login-retries
  Rate-limit login attempts
    0/1 subtasks · Waits for 2026-12-01-fix-login-retries
    2026-12-01-rate-limit-login-attempts
  Upgrade the HTTP client
    0/1 subtasks · Waits until Thu Dec 10 at 09:00 UTC
    2026-12-01-upgrade-the-http-client
```

**Another task.** An agent makes its own task wait with `tasks_wait`, which returns the task to
`00_todo/`. If the other task is missing or blocked, the loop blocks the waiting task too, with a
decision that says why. If a commit lands after the agent returned the task, the loop refuses the
wait and stops, unless the commit carries another task's `Coop-Task` trailer. The task goes back
to `10_in_progress/` with the commit kept.

To order the queue, an agent in a loop or an interactive session sets or removes another todo
task's line with `tasks_set_waits_on`, and needs no one's permission for it. A person does the same
with `coop tasks edit <id> --waits-on <id>` or `--no-waits-on`. Both refuse a wait on the task
itself, on a task that is missing or done, or on a task that waits for this one in turn, and note in
the task's `log.md` who set or removed the wait. A task filed with `tasks_propose` can carry a
`waits_on` from the start.

**A time,** such as the end of a dependency's cooldown. `coop tasks add --not-before <time>` writes
the line for you, and so does an agent that files a task with `tasks_propose` and a `not_before`
time. Until that time, `coop tasks claim` and the in-box `tasks_claim` refuse the task.
After it, the task is ordinary todo work, and the line can stay. To start the task sooner, change
or delete the line. When only such tasks are left, the loop says when the next one can start and
goes on to its final review.

**A host session,** when the task's next step needs access that only the host has. The task stays
in `00_todo/` or `10_in_progress/`. `coop tasks watch` shows the reason, an interactive box's
`tasks_claim` refuses the task, and `coop tasks claim <id>` on the host still works. A run that
stops because only such tasks remain exits `1`, and its final report says to continue in a host
session. A worker in a box that reaches this point:

1. saves the changes it prepared and its evidence, and writes the checks still pending and the
   next action in `state.md`
2. keeps a patch of the task's changes in `artifacts/`, with its base revision and changed paths,
   and leaves unrelated edits in the checkout unchanged
3. records the reason with `tasks_update_state`, then stops, without completing or blocking the
   task

Continue the task in a host session. Once the task can run in a box again, end the wait on the
host:

```sh
coop tasks resume 2026-12-01-describe-the-build
```

co:op removes the `needs_host` line, changes nothing else in `task.md`, and prints the path of each
file it changed. It refuses, and changes nothing, while a box works on the task, while a running
agent session other than yours holds its claim, and for a task with no `needs_host` line. A box
has no `coop`, and its task tools cannot remove the line, so only the host ends the wait.

A fork keeps its assignment and its prepared changes, and its task has two `task.md` files: the
project's, and the copy the fork's agent reads. While the task waits, `coop fork <name>` prints the
path of each:

```text
Fork docs needs a host session before it can resume 2026-12-01-describe-the-build.
  Fetch the npm packages
  Project task: /work/app/.agent/tasks/10_in_progress/2026-12-01-describe-the-build/task.md
  Fork copy:    /work/app-forks/docs/.coop/task-executions/9b57…/9a78…/tasks/10_in_progress/2026-12-01-describe-the-build/task.md
  Write the host results in either file.
  Resume:    coop tasks resume 2026-12-01-describe-the-build
  Continue:  coop fork docs claude --loop
```

Run the host check in the fork's workspace and write the results in either file. Then
`coop tasks resume <id>` removes `needs_host` from both files and prints both paths. When the fork
resumes, text you changed only in the project's file is
copied into the fork's copy, and the fork says so. If the text of both files changed in different
ways, the fork starts no box and names both files: make them the same, then run it again. The fork
prints the same two paths when it hands the task back with both files changed, and so do
`coop fork stop` and `coop fork rework` when they hand it back. A newer
reason in the fork's copy stays when you remove only the project's line by hand. Other files, such as a
log under `artifacts/`, go in the fork's copy of the task folder, next to its `task.md`.

The `rank` line is always the project's: the order you set with `coop tasks edit` stays when the fork
hands the task back. When the fork finishes the task, text you changed in the project's file stays
too. `coop fork merge` keeps it if the checklist in the project's file is the one the fork ticked.
If the checklist differs, the merge lands nothing and names both files: make the checklist lines in
the project's file the same as in the fork's copy, then merge again.

### How a local task shares work

Local loop workers, including custom `work.command` scripts, get a private
checkout at the usual path inside the box. With `--debug-on-fail`, the shell
opens the failed attempt’s checkout. You can inspect the task and its logs,
edit the source and try Git commands. The shell has a read-only task snapshot.
Exit to let the worker retry with your changes.

Ordinary source edits travel between the box and your editor. If Git moves or
both sides change the same file, co:op keeps the separate versions for review.
A wait or an interrupted run keeps the task’s private Git history, staging and
unfinished operations for the next attempt.

When the worker completes a task, co:op checks its commit and installs the
changed paths on the original branch. You can keep unrelated staged and
unstaged edits. If someone closes another task during the run, co:op can
apply the worker’s changes on top when the two changes are independent and
co:op can verify the other completion.

If you commit in the project while a task is in progress, co:op moves the
task's changes onto your commit in the private checkout. This also works after
you amend, rebase or undo a commit. The agent checks and commits the changes
again before they reach your branch. If you both changed the same lines, the
agent gets both versions and resolves them.

co:op sets the task aside with its work kept, and continues with the others,
when the changes cannot be joined. Examples are a binary file that you both
changed and a file that only one of you deleted. It does the same when the
finished task changes a file that you have edited and not committed. Commit
that edit, then repeat the loop command.

If an update needs your approval, the task stays in progress. The loop
continues with independent tasks. Tasks that depend on this one wait.
If another task changes the base commit, co:op prepares a fresh review
when the changes are independent. After a commit of your own, the agent checks
the task again first. An earlier answer cannot apply either. Open
`coop approve` in the project, review the files together, then repeat the
loop command. co:op checks your answer against the same files and commit.
An unchanged, approved update can finish without another worker turn.
Declining leaves the proposed commit in the private checkout.

### Files that run on your computer

When a task's commit adds or changes a file that runs a command on your computer, such as a Git
hook, a `Makefile` or the `scripts` of a `package.json`, the loop lists it under the task's
completion line with what runs it:

```text
✓ Task completed: Add the release check · 2/2 subtasks
  Runs on this computer
    .githooks/pre-commit — Git hook
    Makefile — make
```

A run that reaches its final review lists the files of all its commits once more under `Runs on
this computer` in its closing summary. Under **Uncommitted files that run on this computer**,
it lists edits left in the working folder or staged for commit since the loop started. That can
include a change you made in another window. Earlier edits left alone stay quiet. The list
includes files Git ignores individually, like a local settings file, and skips whole ignored
folders like dependency trees. If the comparison hits a limit or a file cannot be read, the
summary says so. Neither list changes what passes review.
[Files that run on your computer](forks.md#files-that-run-on-your-computer) has the whole table.

### Git state a task changed

The recovery commands below apply only in the checkout that ran the task.
For a built-in worker that means the task’s private checkout. Running them
in your own checkout would change your own refs.

After each task attempt the loop lists refs that are gone or rewritten, dropped stash entries,
changed submodule `.git` files and an unfinished rebase or merge that the attempt left. A command
that puts the earlier state back is on the line under its row. New commits on a branch are not
listed.

```text
  Git state changed while this box ran
    refs/tags/v1.2.0 · moved from 91ab3c0 to 7de2f15, old commit exists
      git update-ref refs/tags/v1.2.0 91ab3c0e5d4f3a2b1c0d9e8f7a6b5c4d3e2f1a0b
```

An attempt that changed none of these prints nothing, and one that failed or stopped the run
prints its list too. Reviews and [fork rebase attempts](forks.md#when-forks-conflict)
use private checkouts. Their temporary Git operations stay there.
[What changed in Git while a box ran](box.md#what-changed-in-git-while-a-box-ran) explains each row.

## Exit codes

A cron job or CI can act on the loop's exit code without parsing its output:

| Exit code | Meaning |
|---|---|
| `0` | The final review passed, and verify if it is enabled. Also a successful `--max-tasks` pause before the final review. |
| `1` | A failure, an unverified final pass, or work still left to do. A preset or `.agent/loop.yaml` that fails to load also exits `1`. |
| `2` | A usage error, such as an unknown option, target or preset. |
| `3` | Nothing else can run and a task is blocked for your decision, including one the review reopened in every round up to the limit. Answer with `coop tasks decisions -i`, then run the loop again. |
| `130` | The run was interrupted before the final verdict. |

A run that leaves only tasks waiting for their `not_before` time exits `0`, because those tasks
aren't work left to do. A loop that stops before its final review, such as after a `--max-tasks`
pause, leaves that review pending. `coop tasks` says so under its listing and prints the command
that finishes it, and `coop tasks watch --json` lists the waiting tasks under `pending_reviews`.
Finish it with the same command without the limit, or review only:

```bash
coop loop codex --max-tasks 3   # exits 0, the review stays pending
coop loop codex                 # the rest, then the final review
coop loop codex --review-only   # or: only the pending review
```

`--review-only` works the tasks the review reopens and starts no other task. Preflight doesn't
run, and `--review-only` can't be combined with `--max-tasks`. With `--review-task <id>`, the loop reviews
those tasks and stops.

When other agents hold every remaining task, the loop runs the final review, and verify if
enabled, for the tasks this run completed. It works only on tasks that review reopens, lists the
held tasks in its report, and stops without waiting for them or taking them over.

In both cases the exit code reports that review alone:

| Exit code | The review |
|---|---|
| `0` | passed, or with `--review-only` no review was pending |
| `1` | failed, or a task it reopened is unfinished. Also a run that completed no tasks while other agents hold the rest. |
| `3` | has a task that waits for your decision |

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

To work on a task yourself, claim it:

```bash
coop tasks claim login-retries           # yours, and loops skip it
coop tasks release login-retries         # back to todo, with notes
coop tasks claim login-retries --force   # take over another claim
```

Your claim records you as the owner without holding a lock, and never expires. Only `release`,
`block`, `unblock` or `done` clears it. The loop shows the owner and the `coop tasks release <id>`
command, and an agent's claim over it, on the host or in a box, is refused with a message that says
you hold the task.

`--force` takes over a person's claim, or the claim of another running process. In the second
case, co:op ends that process's `coop tasks lease`. From then on that process can't complete,
block, release or lease the task, on the host or in a box, and can claim it back only with
`--force`.

If you delete a claimed task's folder, or the whole task queue, and add a task with the same ID
again, the old claim still holds that ID, and co:op treats it as the task's claim. Loops skip the
task, and `coop tasks claim <id>` replaces the claim and names it in the task's `log.md`. Release,
block, unblock, done, `coop tasks rm` and `coop loop --preflight` clear it by the same rules as any
other claim.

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
hold other sessions open. `coop init` sets the hook up in new projects.

`coop init` also installs a fast format check for commits:

| Who commits | How the check runs |
|---|---|
| Claude | a Claude hook |
| any other committer, such as Antigravity, Codex, Grok or `git commit` | the Git hook `.githooks/pre-commit`, through `core.hooksPath` |

Git tracks the hook files, but `core.hooksPath` is local, so run `coop init` in each new clone to
enable them there. To skip the check for one commit, use `git commit --no-verify`.

A fresh setup enables the generated checks automatically. If enabling Git hooks would
also run existing scripts, `coop init` lists them for review in `coop approve`. The
review includes linked worktrees. A setup plan can also include those hooks directly.
If new Claude settings would run a custom commit gate, review it in `coop approve`.
Claude can run that script before every Bash command. Declining leaves your files
in place. Other programs can still run hooks they already have enabled.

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
- the task has the [expected commits or evidence for a no-change outcome](#commits-and-trailers) and a final `state.md`

The reviewer reopens a task that falls short. The loop then works the queue and reviews again,
until nothing is reopened or the round limit is reached. At the limit, co:op blocks that task for
your decision and doesn't report it as done.

The limit is half the number of tasks the run worked, rounded down, but at least 3 and at most
`signoff.rounds`, which defaults to `5`:

| Tasks worked | Review rounds with the default `signoff.rounds` |
|---|---|
| 1 to 7 | 3 |
| 8 or 9 | 4 |
| 10 or more | 5 |

`signoff.rounds` must be 1 or more. A value below 3 sets the limit to that value.

When a round's tasks don't fit one review prompt, the round runs in parts, one reviewer after
another, each with an equal share of the tasks. Each part's reviewer reviews and reopens only its
own tasks. The number of parts stays the one the first part named unless a later prompt outgrows
its part. The tasks any part reopened are worked after the last part, and the round counts once
toward the limit. If a run stops between parts, the next `coop loop` reviews
the remaining parts in the same round before it works what the earlier parts reopened. Final
verification runs in parts the same way.

If the review instructions don't fit a box with even one task, no reviewer starts: the final review
stops the run, and the final verification leaves the work unverified. The message gives the size
and how much of it is `signoff.prompt` or `verify.prompt`. A pending review keeps the prompts of
the run that started it, so a shorter prompt in `loop.yaml` doesn't change it. Set a shorter
prompt in `loop.yaml`, then run `coop loop --reread-prompts` in a terminal. For that run, the
review uses the prompt in `loop.yaml` in place of a stored one that doesn't fit. The pending review
keeps its stored prompts, so a run without the option that resumes it fails the same way. A fork's
loop has no such option.

Each worker runs the checks your project requires for its own task and records them in the task's
`state.md`, which co:op finalizes before the review. The reviewer inspects the code and test
coverage, and relies on that record instead of running the checks again. If a check is missing,
failed or outdated, the reviewer reopens the task and tells the worker what to check.

If your project runs its full checks once at the end of a batch, say so in `AGENTS.md` and in
`signoff.prompt`. Workers on narrow tasks then leave those checks to the final review, which
reopens the latest task to run them. If they pass, that worker records the result without a new
commit. If one fails, the worker fixes the cause.

`writes:` under `signoff` sets what the reviewer may change:

| `writes:` | The reviewer |
|---|---|
| `tasks` (default) | only reports findings. The repository and task queues are read-only. |
| `repo` | may also commit fixes to source, on top of the commit it reviewed, without merges or `Coop-Task` trailers. co:op lists those commits after the verdict. Uncommitted changes or rewritten history still fail the review. |

Either way, every task queue stays read-only and the host applies changes to task state. The
reviewer's reply ends with a PASS or FAIL verdict that lists the task IDs to reopen, and co:op
checks the whole verdict and reopens those tasks in one transaction. Reviewers never edit a
completed task in place. If a task moved through the queue incorrectly, they reopen it and report
that too.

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

### Reopen a finished task

To send an agent your feedback on a finished task, reopen the task with it:

```bash
coop tasks reopen login-retries "Stop retrying after a 401."
```

co:op adds the feedback to the task's `task.md` under `## Feedback`, quoted, with one new subtask
for it, and returns the task to todo. The next worker reads your feedback before anything else.
The task keeps its commit with the `Coop-Task` trailer. If a follow-up commit outside the
loop carries the same trailer, co:op can keep both. The newer commit must build on the older
one, change files and have just one parent. The fix follows the same rules as a final review's
reopen, below. The final review checks the original commits and the fix together.

A task with no commit carrying its trailer returns as ordinary work. A fork doesn't take a
reopened task: `coop loop` in the project works it. To send feedback on a fork's work before you
merge it, use `coop fork rework` ([forks](forks.md#request-changes)).

`coop tasks reopen` refuses while a loop's final review is running. If more than two commits
carry the trailer or co:op can't keep the pair, it exits with code 3, so a script or the
desktop app can add a task for the fix instead. A blocked task takes your answer through `coop tasks unblock`.

### Commits and trailers

A new task the loop implements needs one commit with its `Coop-Task: <id>` trailer. In a box, a Git
hook adds the trailer to each commit, with a `Co-authored-by` line for co:op and the target:

```text
Stop retrying after an expired session

Co-authored-by: coop (claude:opus@work) <noreply@coop.dev>
Coop-Task: 2026-12-01-fix-login-retries
```

If a commit lacks the trailer, `tasks_complete` refuses and the worker repairs the commit.

For a task that hasn't been reopened, co:op checks:

- It has one commit with its trailer, or a recorded no-change outcome with its evidence:
  `already_satisfied`, `could_not_reproduce` or `wont_fix`.
- That commit is in the current iteration's commit range and is the only match reachable from
  `HEAD`. A second matching commit returns the task to in progress.
- A task whose one commit is already in history, below `HEAD`, closes with `already_satisfied`
  when the worker changed nothing. A task a final review reopened does not.
- No worker added a trailer for another task or rewrote another task's commit. co:op checks every
  attempt, including failed attempts, before it allows a retry.

A worker's task tools change only the task the loop assigned it. `tasks_update_state`,
`tasks_append_log`, `tasks_set_subtasks`, `tasks_complete` and `tasks_block` refuse any other task
and name the assigned one. The worker can still read every task, file new ones with `tasks_propose`
and order the queue with `tasks_set_waits_on`. An interactive session has no assigned task, so its
tools keep working on any task nobody else holds.

The review covers only tasks that the host accepted as completed during this run. If another task
reaches done without its lock, co:op returns that task to in progress. The worker's own completion
still goes through its usual checks and review, and the rejected move needs no other commit or
action from you.

When the review or a person reopens a task, the worker never amends or rewrites the bound commit.
The worker adds no commit when only check evidence was missing, or one repair commit without a
trailer on top of `HEAD`, which co:op binds to the task.

If a repair already carries the reopened task's trailer, block the task and accept the repair on
the host:

```bash
coop tasks unblock login-retries "accept this repair"
```

co:op accepts exactly one additional commit that changes files and builds on the reviewed history.
The task returns to todo for verification. Its final review keeps the original finding and checks
both commits. Other extra or changed commits with the trailer are still refused, and co:op lists
them.

If the loop warns at startup that an unfinished task has several commits with its `Coop-Task`
trailer, a loop can't finish that task. Finish the work, then close the task on the host with
`coop tasks done <id>` while no loop is running. You don't need to rewrite its commits.

## Configure the loop

Configure the loop in one committed `.agent/loop.yaml`, with a section per step:

| Section | Step |
|---|---|
| `preflight` | the queue check before work starts |
| `work` | the agents that work on the tasks |
| `between` | the review after each task |
| `signoff` | the final review |
| `verify` | an optional pass over the affected features after the final review |

This file has a cheaper model do the work, a stronger one review it, and an end-to-end pass after
the review:

```yaml
# .agent/loop.yaml
work:
  agent: [claude:sonnet]
signoff:
  agent: [claude:opus]
  prompt: |
    Check that user-visible changes are described in the changelog.
verify:
  enabled: true
  prompt: |
    Test the features in {loop.affected} end to end.
    Report failures with the task IDs they affect.
```

Every field is optional, and without the file co:op uses its built-in defaults. `coop init` writes
a starter file with every setting commented out.

| Setting | Default | What it does |
|---|---|---|
| `work.agent` | none | The models that work the tasks when `coop loop` gets no target or preset. A target or preset you pass replaces it. The loop skips an entry with no signed-in account, names it with its sign-in command, and stops before any work when no entry has one. |
| `signoff.agent` | the work agent | The final review's models. |
| `between.agent`, `verify.agent` | the `signoff` agent | Those steps' models. |
| `signoff.prompt` | none | Checks added to the built-in final review. co:op reopens a task that fails one, as it does for a built-in check. |
| `signoff.rounds` | `5` | The most review rounds. See [Final review](#final-review). |
| `between.enabled` | `false` | Reviews each task after it completes. Needs `between.prompt`. |
| `between.prompt` | none | That review's instructions. It can reopen the task. |
| `verify.enabled` | `false` | Runs a pass after the final review. Needs `verify.prompt`. |
| `verify.prompt` | none | That pass's instructions. |
| `between.writes`, `signoff.writes`, `verify.writes` | `tasks` | `repo` lets that reviewer commit fixes. |
| `preflight.enabled` | `false` | Runs the queue check before every loop. `--preflight` does it for one run. |
| `preflight.prompt` | none | Adds an agent pass to the queue check. |
| `work.command` | none | Replaces each iteration's command and turns off the other steps. |
| `mcp` | `true` | `false` runs every step without your MCP servers. `--no-mcp` does it for one run. |

Each `agent:` takes a list of targets (`<agent>[:<model>][/<effort>][+fast][@<account>]`) or presets,
tried in order at a usage limit. A preset runs its lead targets at its place in the list. An entry
that is neither stops the loop before it starts, with the step in the message.

Prompts for `between`, `signoff` and `verify` can use these variables:

| Variable | Replaced with |
|---|---|
| `{loop.changes}` | the completed tasks, their commits and changed files |
| `{loop.tasks}` | the completed task IDs |
| `{loop.affected}` | the areas this run changed, such as `docs` or `internal/box` |

A task that changes a file that defines the gate is always reviewed before the next task starts,
even with `between` off. It uses the `between` agent and prompt if set, or else the `signoff`
agent and a built-in prompt. These files define the gate:

- `Makefile` and `GNUmakefile`
- `.github/workflows/` and `.claude/hooks/`
- the Claude settings files, the sweep skill and `queue-guard.sh`
- `.agent/project.yaml`, `.agent/loop.yaml` and `.agent/presets/`

If your gate also depends on wrapper scripts or ordinary source files, list their exact
repo-relative paths under `gate_sources:` in `.agent/project.yaml`:

```yaml
gate_sources: [run, tools/internal/devtool/gates.go]
```

The loop uses the list it read at startup, so a task can't avoid the review by editing the list.
Restart the loop to apply a change to it. Reviewers also get the relevant rule paths from the
loop's starting `context.routes` and any new paths that apply. Editing a route during a run
doesn't remove the earlier rule from that review. Rule files and other project settings stay live.

The review also covers a gate file that the work changed and did not commit, because the next
task's checks read the file on disk. Before each work attempt the loop records what these files
hold, and after it compares them. A file that differs from its record and from the last commit is
printed as `Changed during a work attempt, not committed: <file>` and reviewed when the task
completes, with its difference from the last commit. A file that was already changed when the
attempt started is not counted, and neither is a file put back as it was. Under kernel filesystem
protection a box cannot write `.claude/settings.json`, `.claude/settings.local.json` or
`.claude/hooks/` in the project's own checkout, so a change to those is not counted either.

The loop cannot tell which session changed a file. If you or another agent edit a gate file while
a work attempt runs and leave it uncommitted, that edit is reviewed with the task. Git's ignore
rules apply: an ignored file is compared only when `gate_sources:` names it.

If Git can't tell co:op which files a task changed, the loop stops, because the task may have
changed the gate. Run the command the loop prints to review that task before other work. The
final review also stops if co:op can't read the run's changes.

## The .agent/ folder

`coop init` creates an `.agent/` folder that holds the task queue, the project's settings and the
knowledge your agents share. Every agent reads it when it starts and after its conversation is
compacted. Git ignores the task queue and other local state, and tracks the knowledge and rules
(`kb/`, including `kb/rules/`), workflows (`skills/`, `presets/`), fallback Claude settings
(`claude/`), `project.yaml`, `loop.yaml`, `compose.yml`, `Dockerfile` and `tasks/README.md`.

`coop init` commits none of the files it writes. `coop init --commit` lists the ones your last
commit lacks and commits only those after you agree. A [fork](forks.md) starts from your last
commit, so make this commit before your first fork.

| Path | What it's for |
|---|---|
| `tasks/` | The task queue, one folder per task. A task folder holds `task.md` and, as needed, `spec.md`, `log.md`, `state.md` and `decision.md`. `coop tasks` moves the folder between states. |
| `runs/` | Stage and peer logs. Daily cleanup keeps the newest 400 project runs, the last 24 hours and runs referenced by tasks. It leaves a running loop and fork accounting alone. |
| the backlog | Work for later, as task folders in `tasks/xx_backlog/` (`coop backlog`). The loop and the sweep `Stop` hook skip them. `coop backlog promote <id>` moves one into `tasks/00_todo/` when it is ready. |
| `kb/` | Committed notes on subsystems, how they interact, and problems that are hard to spot from the code alone. |
| `kb/rules/` | Committed rules that tell agents how to work in the project. Corrections become rules here. |
| `claude/` | Fallback user-level Claude settings and hooks, for repos with no matching files in the project's `.claude/`. Committed. |
| `project.yaml` | Committed project settings: [`subprojects:`](#monorepos), [`serve:` ports](box.md#dev-servers-in-your-browser), the box's settings (`box:`), the merge `gate:` and extra `gate_sources:`. See [project settings](configuration.md#project-settings-agentprojectyaml). |

On a fresh setup, `coop init` also installs workflow skills into `.agent/skills/` and links the
selected agents to that folder:

| Skill | What it's for |
|---|---|
| `/coop-setup` | setting up and checking the project in its box after `coop init` |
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
`coop tasks queues`:

| Command | Prints |
|---|---|
| `coop tasks queues` | every queue's path |
| `coop tasks queues --held` | the in-progress task folders that a fork, a running loop or another live agent holds, which a sweep must skip |
| `coop tasks queues --waiting` | the todo task folders that can't start yet, because they wait for another task or for their `not_before` time |

## Parallel forks

To finish a queue sooner, run several loops at once, each unattended in its own [fork](forks.md).
They all take tasks from the same queue in your project, called the canonical queue, and the host
assigns each task to one fork:

```bash
coop fork perf codex       --loop -d # each fork takes a different task
coop fork deps antigravity --loop -d
coop fork docs claude      --loop -d

coop tasks watch                     # the queue and each fork's task
coop fork ls                         # state, task, diff and cost
coop fork logs -f                    # follow every fork's log at once
coop fork stop perf                  # stop one fork's loop
```

`-d` (`--detach`) runs the loop in the background and saves its output in a private log. Read the
log with `coop fork logs <name>`, and one task's attempts in it with `--task <id>`. A restarted loop appends to the same log, after a line that says
it started again; `-f` starts at that line of the latest run, and `-f --all` at the first run.
Recreating the fork starts a new log. When a fork finishes its available work,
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
them in the order you give them:

```bash
coop fork api codex -d --tasks services/api/.agent/tasks
```

`--tasks` selects an existing queue and doesn't divide it, so use separate queues only for parts of
the project that already have their own work. Only a fork's `--tasks` can be an absolute path
outside the project. The fork uses that queue in place, without copying it or changing its path.
`COOP_TASKS` accepts only queues inside the project, and `coop loop`, `coop tasks` and
`coop backlog` refuse to run in a folder outside a Git repository.

A fork does not take a task that a final review reopened. `coop loop` in the project works it,
because the review checks the fix against the project's history.

A fork receives only its assigned task, under `.coop/task-executions/`. Restarting the same fork
resumes that task, and another fork can't claim it. A fork recreated under the same name is a new
generation.

### Gates that run at the same time

Agents that run at the same time also run their full gates at the same time, which can overload
the host until tests time out. To limit that, tell your agents to run the gate through
`coop-gate-slot`, which every box has:

```bash
coop-gate-slot make check
```

- A project and its ordinary forks run at most two gates at once. A third prints
  `Waiting for another gate to finish` and starts when a slot is free, so its timeouts count only
  from then.
- A wait ends after 90 minutes with a diagnostic. This allows time for two 40-minute checks
  and a margin. The waiting gate exits without running its command. Check which gates are
  still running before retrying. This limit never stops a check that already has a slot.
- A project's isolated forks and their candidate checks share a separate pair of slots.
  They keep separate writable caches. A gate you run directly on the host takes none of
  the boxes' slots.
- The `coop fork merge` gate takes a slot too.
- A gate started inside another gate runs in the outer gate's slot, so a `gate:` command that
  already starts with `coop-gate-slot` doesn't wait for a second slot.
- With caching and a managed image, co:op queues gates on the host. A box can use both
  slots while no other box needs one. When a slot opens, a waiting box with no running
  gate goes first. The check runs in the box. Closing the connection releases its place.
- Docker and OrbStack also keep the lock files used by older boxes. Ordinary forks share
  them through the project's cache. Isolated forks share only the two read-only lock files.
  If a shell starts without the host queue, it can still use these locks.

On Docker, `coop-gate-slot` prefers memory for temporary files because many tests write
and sync small files. A gate keeps any `TMPDIR` and `GOTMPDIR` you set.

- Managed gates on the same Docker daemon share a memory allowance across projects.
  co:op counts each gate's maximum temporary storage against three quarters of the
  daemon's memory. If the allowance is busy or unknown, the gate can start on disk
  as soon as it gets its normal project slot. A direct fork check with less than
  4 GiB of temporary memory uses disk and leaves the allowance for other boxes.
- Without a `TMPDIR`, the helper creates a private folder in `/tmp/coop-gate` if at least
  4 GiB is free there. It checks available memory in the Linux VM and the box
  (cgroup v1 or v2) when reported. If either has less than 4 GiB available,
  the helper uses a private folder on the box's disk in `/tmp`.
  The gate and its nested commands share that folder. Other commands keep their usual paths.
- The memory mount can hold a quarter of the box's memory limit (`COOP_MEMORY`), rounded
  down to whole MiB with a 1 MiB minimum. Without a limit it can hold 4 GiB. Only files
  actually stored there count toward the box's memory use.
- The helper removes its folder when the gate ends. On the memory mount, the next gate
  cleans up abandoned folders older than four hours only if it can lock them. A long
  build keeps its folder for the entire run. The box discards abandoned disk folders
  and folders created without `flock` when it exits.

### Stop or remove a fork

A stale or crashed worker shows as `cleanup needed` in `coop fork ls`, and as `cleanup` with
`--json`. Run `coop fork stop <name>` to clean it up. If co:op started the worker on another
operating system, such as a Linux container that shares the folder, the listing says so. Stop that
worker on the system where it started, because co:op can't check it from here.

`stop` removes only that fork's containers, even if another repository has a fork with the same
name. Running it twice is safe.

Remove an unused fork with `coop fork rm <name>`. `--yes` skips the confirmation prompt. With
`--force`, the command may also:

- stop a detached worker
- discard uncommitted or unmerged Git work, the reviewed commits and proposed tasks
- return the fork's assigned tasks to their original queue
