# Tasks

The work queue. **A task is a folder, and its state is which directory it's in:**

- `00_todo/<id>/`         — not started (the loop picks the next from here)
- `10_in_progress/<id>/`  — claimed/active (the loop resumes one of these)
- `50_blocked/<id>/`      — parked on a human decision (NOT picked; has a `decision.md`)
- `99_done/<id>/`         — shipped/archived (never loaded by the loop)

The numeric prefix is just a sort key: it makes a plain `ls .agent/tasks` list the states in
lifecycle order instead of alphabetically (`99_` keeps done last). `coop tasks` prints the
clean names — todo · in_progress · blocked · done.

There's one more directory, off to the side of the lifecycle:

- `xx_backlog/<id>/`      — unscheduled ideas (`xx_` sorts it last; NOT picked by the loop)

The backlog is the **same folder format**, but it lives OUTSIDE the lifecycle: the loop, the
Stop hook, `coop tasks`, and every counter ignore it, so an idea waits there with no nagging.
Manage it with `coop backlog` — `add "<title>"` to capture, `promote <id>` to move it into
`00_todo/` when it's ready (a folder move, not a rewrite), `rm <id>` to drop it. Only the
genuinely large belongs in the backlog — work one iteration couldn't finish, or that needs a spec
or a decision before anyone can start; everything else goes in `00_todo/`, and so does a close call.
To set a todo task aside, run `coop tasks park <id> ["<reason>"]`: it moves to the backlog with
its reason in `log.md`, and `promote` returns it to `00_todo/`.

A state change is a folder move — use the commands, not a manual `mv`:
`coop tasks claim <id>` · `block <id>` · `unblock <id>` · `done <id>`.
The directory IS the status; there is no status field to keep in sync. A finished task is
**moved** to `99_done/`, never deleted — agents only move tasks between states. Pruning the
archive is a manual, human step: `coop tasks rm --all-done`.

## A task folder (`<id>` is `YYYY-MM-DD-<slug>`)

    10_in_progress/2026-06-26-timeout-fail-closed/
      task.md        REQUIRED — frontmatter + Context / Acceptance / Approach + subtasks
      log.md         append-only journal — what you did and WHY (newest last)
      state.md       overwritten resume snapshot — where you are / the next action
      spec.md        optional — the design, when it outgrows task.md's Approach
      decision.md    the decision: pending in 50_blocked/, kept with its answer after unblock
      screenshots/   optional — screenshots, the common visual deliverable (git-ignored)
      artifacts/     optional — durable evidence retained with the completed task (git-ignored)
      tmp/           optional — resumable disposable work, removed when the task reaches done

`coop tasks add "<title>"` seeds **task.md + log.md + state.md**. This README's indented
`task.md` block below `**Template:**` is the live source for new tasks in this queue;
`coop backlog add`, in-box proposals, and fork imports use it too. A subproject's own
`.agent/tasks/README.md` controls only its queue, and `--tasks <path>` selects that queue's
README. There is no root-template inheritance. Without a README or a `**Template:**` marker in
its `task.md` section, co:op uses its built-in starter. A malformed declared template fails before
creating a task folder. Edit literal `- [ ]` lines to add or remove default gates; keep at least one
checklist item and at most one `<…>` step placeholder. Repeated `--subtask` values replace
that placeholder and leave literal defaults intact (or append if there is no placeholder).

Each seeded file opens with a short
HTML-comment header that explains the file (so it's self-documenting, yet renders clean once
filled). Adding with the content flags (`--context/--acceptance/--approach/--subtask`) fills
task.md instead, so it gets no header — there is nothing left to replace. `coop tasks block
<id>` adds **decision.md**. You add `spec.md` yourself (or via `/spec`) only when the design is
substantial. Every file is plain markdown. Only the `task.md` Template block is a live
creation template; the log/state/decision blocks below document their generated shape.

---

## task.md — the spec (REQUIRED)

A fresh agent must be able to work the task from this file alone: the problem, the bar for
"done", and the plan. Keep the body short; move a big design into `spec.md`. A freshly-added
task is a stub: whoever picks it up replaces every `<…>` placeholder *before* writing code —
that thinking is step one — or `coop tasks block`s it if they can't yet. The generated
header comment says exactly this, so the reminder travels with the task.

**Template:**

    ---
    id: 2026-06-26-<slug>
    title: <one-line outcome>
    labels: []
    updated: <ISO-8601 timestamp>
    ---

    # <one-line outcome>

    **Context:** <the problem, why it matters, and where it happens>

    **Acceptance criteria:** <the result and checks that prove the work is finished>

    **Approach:** <the steps to take; use spec.md for a longer plan>

    ## Subtasks

    - [ ] <a small step with a way to check it worked>

**Example:**

    ---
    id: 2026-06-26-timeout-fail-closed
    title: An unparseable REQUEST_TIMEOUT falls back to the default, not to 0
    labels: [reliability]
    updated: 2026-06-26T09:00:00Z
    ---

    # An unparseable REQUEST_TIMEOUT falls back to the default, not to 0

    **Context:** A typo like `REQUEST_TIMEOUT=30sec` parses to 0, which disables the timeout
    instead of shortening it — one slow upstream then hangs the whole request pool. The parse
    lives in the startup config loader.

    **Acceptance criteria:** The gate green; a new test asserts an unparseable value keeps the
    documented default and never 0, and the README states the accepted format.

    **Approach:** Parse strictly; on error keep the default and log it once. Table-test it.

    ## Subtasks
    - [x] parse strictly; unparseable → documented default
    - [ ] table test for typo / empty / valid
    - [ ] document the accepted format in the README

A subtask is a `- [ ]` line; `[x]` marks it done and `coop tasks` shows the count. Lines inside
fenced code blocks don't count, so you can paste examples freely.

A task a person reopened with `coop tasks reopen <id> "<feedback>"` carries a `## Feedback` section
just before `## Subtasks`: one round per reopen, newest last, every line of the person's words quoted
with `> ` so they can't add subtasks or sections. Each round adds one `Address feedback round <n>`
subtask, so the task can't close again with the round unanswered.

The loop takes todo tasks in folder order. To move one ahead or back, add `priority: high` or
`priority: low` to its frontmatter; a task without the field is `normal`, and `coop tasks lint`
rejects any other value.

A task that must not start before a certain time carries that time in its frontmatter, in RFC 3339
form: `not_before: 2026-12-01T14:08:00Z` (`coop tasks add --not-before <time>` writes it). Until
then the loop and forks skip the task, a claim is refused, and `coop tasks` shows when it can start.
It stays in `00_todo/` and is not blocked, since nobody has to decide anything. Once the time has
passed the line changes nothing and can stay. To start the task sooner, change or delete the line.
`coop tasks lint` names a value it cannot read, and a task with such a value does not wait.

When only a host session can continue a task, keep it in its current lifecycle folder and add
`needs_host: "<short reason>"` to `task.md`. The loop and forks skip marked Todo and InProgress
tasks; `coop tasks ls` and `coop tasks watch` show the reason. An interactive box's `tasks_claim`
refuses the marker, while a person may still use `coop tasks claim <id>` on the host. A box worker
records the marker with `tasks_update_state` after preserving the prepared candidate and evidence,
the exact pending checks in `state.md`, and the next action. It then stops without claiming
completion or filing a human decision. Resume in a host session. When the task can run in a box
again, a person runs `coop tasks resume <id>` on the host: it removes the line from `task.md`, and
from the fork's copy when a fork holds the task. A run that stops because only host work remains
reports the reason and exits `1`. For a fork, record host results in its retained projected task
folder first; canonical notes are not copied into an existing fork.

---

## state.md — the resume snapshot

The single most useful file for an unattended loop: each iteration is a fresh agent with no
memory of the last, so this is how a task survives an interruption. **Overwrite the whole file**
at every checkpoint (before a commit, before you pause) — it's a snapshot, not a log. Keep it to
a few lines, and on resume read it first.

**Template:**

    # State — <title>

    **Status:** not started
    **Done so far:** —
    **Next action:** <the next concrete step>
    **Traps:** <anything the next session needs to watch for, or —>

**Example** (mid-task):

    # State — REQUEST_TIMEOUT falls back to the default

    **Status:** in progress — strict parse landed, writing tests
    **Done so far:** parse fails → documented default, never 0; committed (a1b2c3d)
    **Next action:** add the table test for "" and "30sec", then update the README
    **Traps:** the timeout is read in TWO places (startup + reload) — keep them in sync

After the final commit, refresh the same snapshot with `**Status:** complete` and
`**Next action:** none`, preserving the useful summary and traps. Then move the folder to done as
the final filesystem action. co:op enforces those two lifecycle values atomically at completion;
missing or malformed snapshots are repaired to a minimal safe form.

---

## log.md — the working journal

Append-only history of what you did and **why** — the decisions, dead ends, and surprises a
reviewer (or the next agent) needs. Add to the bottom; never rewrite it. This is the durable
"why"; `state.md` is just "where am I now".

**Template:**

    # Log — <title>

**Example:**

    # Log — REQUEST_TIMEOUT falls back to the default

    ## 2026-06-26 — one parse site, not two
    - Moved the fallback into the parser itself, so an unparseable value has ONE home
      (the error arm) instead of being handled per call site. Fallback = the default.
    - Dead end: tried defaulting in the caller — too easy to forget at the second call site.

---

## decision.md — a blocked one-way door

A task goes to `50_blocked/` when it hits a choice that's expensive to undo and needs a human.
`coop tasks block <id>` creates this file; the agent fills the question, why it is blocked, the
options, and a recommendation; **the human resolves it — write the Resolution and run `coop tasks unblock <id>`,
or do both at once with `coop tasks unblock <id> "<answer>"`.**
In an interactive box, give the agent your answer. It calls `tasks_unblock` with the task ID and
your answer, saves it in this file, and returns the task to Todo. The tool names the host command
when a fork assignment, audit reopening, or existing task commit needs it.
`coop tasks decisions` lists every open one with its recommendation.
To answer "not now", run `coop tasks park <id> ["<reason>"]`: the task moves to the backlog with
its decision still open, so no preflight re-queues it, and `coop backlog promote <id>` brings it back.

A task can wait on several independent questions. Each is its own `# Decision:` section, with its
own **Resolution** line, in this one file. `coop tasks block <id>` with a question adds it below the
open ones (in a box, call `tasks_block` once per question). The task returns to Todo only once
every question has an answer. `coop tasks unblock <id> "<answer>"` answers the first open question;
`--question <n>` answers question n. While a question is open, an answer another question already
holds needs `--question`, since it may be a retry or the answer to the open one. Keep any text above
the first question in an HTML comment: anything else there counts as an open question.

**Write it for the person, not for an agent.** They read it without the code open, often on a
phone notification first:

- Use simple English: short sentences and everyday words. Leave out function names, file paths,
  commit ids and terms only this code uses, unless the person must run, find or approve that exact
  thing.
- The question says what they are choosing in one line they could answer aloud: "Should a deleted
  secret also leave the project file?", not "Resolve secret unlist semantics".
- Each option says what the person gets and what it costs, then shows it on one small, real case:
  "A. Keep both copies: nothing is lost, but each box grows by 300 MB. Example: your laptop holds
  four boxes, so about 1.2 GB more."
- Say what an option does not cover when the person could think it does: "This does not check
  commits made on GitHub."
- The recommendation is one line: the letter, then the reason in words the person would use.

**Template:**

    # Decision: <the question, in plain words>?

    **Blocks:** this task (<id>).

    **Why it is blocked:** <what happened, and why the task cannot go on without an answer>

    **The decision:** <what needs to be chosen and why you cannot safely proceed>

    **Options:**
    - **A.** <short name>: <what the person gets and what it costs, with one small example>
    - **B.** <short name>: <what the person gets and what it costs, with one small example>

    **Recommendation:** <the letter of your choice, as in "A.", then why>

    ---

    **Resolution:** <!-- Human: write your answer here, or use coop tasks unblock. -->

**Example** (agent filled, awaiting the human):

    # Decision: Should every commit wait for the project's tests?

    **Blocks:** this task (2026-06-26-commit-checks).

    **Why it is blocked:** The checks work, but the full tests take four minutes, and everyone on
    the project would wait for them at each commit.

    **The decision:** Which checks run before a commit is saved. Whatever does not run there runs
    later, when the work is pushed.

    **Options:**
    - **A.** Quick checks only: a commit takes about five seconds, but a failing test shows up
      later. Example: you commit at 10:00, push at noon, and learn then that a test broke.
    - **B.** All tests: a broken commit is stopped at once, but each commit takes four minutes.
      Example: ten small commits in a day cost you forty minutes.
    - **C.** No checks: commits are instant, and mistakes are found only after a push. Neither this
      nor the other options check a commit made on GitHub.

    **Recommendation:** A. It catches the common mistakes, and nobody starts skipping the checks
    to save time.

    ---

    **Resolution:** A — go with env-only.    ← human writes this + `coop tasks unblock <id>`, or in one step: `coop tasks unblock <id> "A — env-only"`

---

## spec.md — the design (optional)

For a task whose plan outgrows task.md's **Approach** (more than ~a screen). Put the durable
design here — the shape, the trade-offs, the rejected alternatives — and keep task.md's Approach
to a one-line pointer. Write it with `/spec`. Small tasks don't need one.

## screenshots/ · artifacts/ · tmp/ (optional, git-ignored)

Capture screenshots only when the UI visibly changes or the task explicitly asks for them.
Skip internal changes, tests, documentation and ordinary command output. Give each changed
view its own `screenshots/<what>/` folder. Save `before.png` before editing an existing view
and `v1.png` for the finished result at the same size, state and scroll position. A new view
needs only `v1.png`. Keep prior versions and use the next number for a later revision.
Only pictures in `screenshots/` appear in Tasks → Screens. If images are present
only in `artifacts/`, completion gives a reminder and leaves the files in place.

`artifacts/` holds other durable evidence a reviewer or future maintainer needs: repros, captured data, the logs that
prove a check ran. Both remain with the task in `99_done/` until a human prunes the archive, so
keep evidence there, not what a build can recreate: for a binary, a release tarball, a toolchain
or an environment, record the commit, sha256 and build command in `log.md` instead.
`coop tasks done` warns when the task folder holds a compiled program or more than 25 MB.

`tmp/` is the task-local workspace for disposable scratch worktrees, patches, builds and generated
files. It follows the task through todo, in-progress, and blocked transitions so interrupted work
can resume. Moving the task to done removes `tmp/` automatically before review; promote anything
worth retaining to `artifacts/` first. All three directories are git-ignored, so they never bloat
a commit. A task folder cannot hold symbolic links: create virtual environments, node_modules and
similar link-heavy trees under /tmp, not the task's tmp/.

---

## Rules

- One task = one outcome = one commit (the code change). The `99_done/` move itself is local — the queue is gitignored.
- Claim with `coop tasks claim <id>` BEFORE you start.
- Blocked? `coop tasks block <id>`, then fill in `50_blocked/<id>/decision.md`.
- Finish with `coop tasks done <id>` — the task is **moved** to `99_done/`, never deleted; co:op
  finalizes its lifecycle fields and removes only disposable `tmp/`. A state write or cleanup
  failure fails completion loudly and an already-done retry finishes the work.
- Pruning the archive is a manual, human step: `coop tasks rm --all-done` (or
  `coop tasks rm <id>` for one). The loop and `/sweep` never do this.
- Only this README, the state folders and `xx_backlog/` live at the queue root. `coop tasks`
  warns about any other file or folder there (hidden ones are left to tools); keep a task's
  evidence in its folder and everything else outside `.agent/tasks`.
- A blocked task MUST carry a `decision.md`. A todo task carries one only with its answer
  (`unblock` keeps it as the record the next worker reads): never delete it.
- Never add a `status:` field — the directory IS the status. `coop tasks lint` checks this.
- Counts / subtask progress / the blocked list are DERIVED — `coop tasks`,
  `coop tasks decisions`. Never hand-maintain them.

Run `coop tasks` to list the queue, `coop tasks add "<title>"` to scaffold a task.
