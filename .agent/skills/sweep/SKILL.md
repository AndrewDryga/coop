---
name: sweep
description: Drain this repo's .agent/tasks/ queue autonomously and run-to-completion, taking EACH task to a ship-ready bar — claim a 00_todo/ task (`coop tasks claim`), build it, gate it green, self-review it against the .agent/kb/rules KB and every hat, ITERATE until clean, COMMIT it on its own, then `coop tasks done` — without quitting early. Use to "work all the tasks" / drain a backlog / run an unattended sweep.
argument-hint: "[optional note or filter]"
allowed-tools: Read, Grep, Glob, Bash, Write, Edit
hooks:
  Stop:
    - hooks:
        - type: command
          command: 'bash "$CLAUDE_PROJECT_DIR/.agent/skills/sweep/queue-guard.sh"'
---

# /sweep — drain the queue to a ship-ready bar, one commit per task

Run the work loop to completion. Claude scopes the queue Stop hook above to this skill's
lifetime; runtimes with a persistent goal/tracker use that too. Scope: this repo's
`.agent/tasks/` (a task is a folder; its state is its directory — `coop tasks` lists
and moves them).

**Be agentic.** Each task is taken to a **ship-ready** bar: built, gated, then
*self-reviewed from every angle it touches and iterated until clean* — and only
**then** committed, on its own. The bar is not "it compiles"; it's "I'd defend
this in review from every hat **and it breaks no house rule.**" The house rules
are the spine: this repo's `AGENTS.md` and the worked examples in `.agent/kb/rules/`.
Build *to* them, then *check the diff against them*.

## 1. Prepare
- Set the runtime's persistent goal/tracker when it exists: do not stop until every scoped task is
  committed and archived or properly blocked, `10_in_progress/` is empty, and `00_todo/` holds no
  task that can start. A task that waits on another task or on a future `not_before:` time is
  skipped: it stays in `00_todo/` and does not hold the sweep.
- Read `AGENTS.md` in full (the gate **and** the contract), `.agent/tasks/README.md`,
  and the `.agent/kb/rules/README.md` index (open a rule card only when a task touches its scope).
  In a box that offers the `coop-tasks` tools, call `tasks_list`; if `coop` is on PATH, run
  `coop tasks`; otherwise inspect the queue state directories directly
  to announce the open `00_todo/` count.

## 2. The loop — claim the next task, repeat until no task can start and 10_in_progress/ is empty
1. **Claim** — in a box with the `coop-tasks` tools, call `tasks_claim`; if `coop` is on PATH, run
   `coop tasks claim <id>`; otherwise move the task folder from `00_todo/` to the existing
   `10_in_progress/` directory yourself. Do this *first*, so a
   parallel agent won't grab it. For a task already in `10_in_progress/`, read its `state.md`,
   `log.md`, claim and current diff. Resume your continuing assignment; reconcile an older claim
   with the user's current direction. Do not take over a separate worker's active task.
   Leave a todo task that cannot start yet in `00_todo/`: one whose `waits_on:` task is
   unfinished, or whose `not_before:` time is still ahead. The queue listing marks both, and a
   claim before that time is refused. The Stop hook does not count them, except that without
   `coop` on PATH, as in a box, it reads only the `not_before:` time.
2. **Build** — wear the hats; obey `AGENTS.md`, match `.agent/kb/rules/` and the
   surrounding style exactly. A short written plan suffices for routine specified work;
   `/spec` for a non-obvious or cross-owner change. `/verify-api` before uncertain APIs.
3. **Verify the changed boundaries** — focused happy/denial-path checks while iterating;
   use the repo's actual owner checks; prose needs no runtime or broad process/race suite.
   Run broad free checks once on the completed executable candidate; unknown/shared/build
   inputs require broad proof. Keep pending campaign proof explicit before archiving a slice.
   Honor the repo's validation rules. Retain failed or missing evidence honestly;
   do not require exhaustive upstream certification merely to review a new feature.
4. **Self-review the diff** without waiting for slow gates, from every angle it touches — correctness, security /
   abuse path, UX, tests (including the failure path), docs, readability — against
   the house rules. Fix what you find; iterate until you'd defend it. Review and test results
   jointly determine readiness; a green test does not replace review or vice versa. Use one
   independent reviewer for substantive work, two for consequential architecture/security
   decisions, and self-review for spelling or fully specified mechanical edits.
5. **Commit** — one focused commit for this task; keep `log.md` (the *what + why*) current, and tick each
   subtask `- [x]` in `task.md` as soon as its part is committed and checked, so `coop tasks` shows real progress.
6. **Final snapshot** — after the commit, refresh `state.md` in `10_in_progress/`: preserve the
   useful summary and traps, set `Status` to `complete`, and set `Next action` to `none`.
7. **Done** — as the final filesystem action, call `tasks_complete` in a box with the `coop-tasks`
   tools, or run `coop tasks done <id>` when `coop` is on PATH; otherwise move the task folder to the
   existing `99_done/` directory yourself. A finished task
   is **moved**, never deleted — leave it in `99_done/`; never run
   `coop tasks rm` (pruning the archive is the human's call). Blocked instead? Fill in
   `decision.md` (question · why it is blocked · options · recommendation), then use `coop tasks block <id>` when
   available or move the folder to the existing `50_blocked/` directory yourself; the box's
   `tasks_block` takes those four and does both. Letter the options A, B, C in order and start
   the recommendation with the letter of the one you choose (`A. <why>`); `tasks_block` and
   `coop tasks block --option` add the letters themselves and refuse a recommendation that names
   no option.
8. Spot unrelated work? Use the proposal route supplied by the current run when there is one.
   Otherwise capture ready work in `00_todo/`: use `coop tasks add` when `coop` is on `PATH`, or
   create a self-contained task folder there. Only genuinely large or unscoped work goes to
   `xx_backlog/` (`coop backlog add` when available, or the same folder fallback). Then return to
   the current task.

## 3. Finish
- When `10_in_progress/` is empty and every task left in `00_todo/` is waiting, run a
  completeness pass: re-check every task
  you moved to `99_done/` against `git log` —
  relevant checks/review green *and* a commit exists. Run pending campaign-wide checks before
  declaring the requested outcome finished. Reopen anything that doesn't hold up with
  `coop tasks claim <id>` when available, or move it back to `10_in_progress/`, and go again.
- Report: tasks shipped, anything parked in the backlog or `50_blocked/`, each task skipped
  because it waits and what it waits for, gate status.
