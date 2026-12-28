# AGENTS.md — the contract every agent in this repo follows.
# CLAUDE.md should symlink here:  ln -s AGENTS.md CLAUDE.md

## BOOT — on a fresh start or after compaction, read in order:
1. this file
2. .agent/tasks/      (the queue + recent 99_done/ — what's left and what shipped; start at .agent/tasks/README.md)
3. .agent/kb/rules/README.md and .agent/kb/README.md  (the two indexes only; open a card when your change touches it)

## How we build (the creed)
- **Boring first.** Reach for the dull, proven shape; clever earns its place only when boring can't do the job — and you can say *why* in one sentence.
- **Wear the hats** before coding: PM (the right, smallest thing?), UX (obvious path; empty/error states handled?), Security (what's the abuse case?), Maintainer (clear in six months?).
- **Done means verified, not done-once** — formatted, gated green, tested including the failure path. Never "should work": show the gate, or say what you couldn't check.
- **Readable, no bloat.** Match the surrounding style; delete more than you add; no knobs nobody asked for; comments say *why*, not *what*.
- **Boy-scout rule.** Fix a small, safe, on-topic mess as you pass through. A separate fix worth doing goes to the QUEUE (`coop tasks add`; in a box: `tasks_propose`, kind task), so the loop takes it soon; the BACKLOG (`coop backlog add`; in a box: `tasks_propose`, kind backlog) takes only the genuinely large — work one iteration couldn't finish, or a spec-sized idea a human must scope first. Close call? Queue it. Never smuggle an unrelated change into the commit.

## Use the agent stack
- **Set the objective.** For anything longer than a quick answer, set the runtime's persistent goal/tracker if it exists (`/goal` or equivalent), and keep it current. If your agent does not have that feature, use `.agent/tasks/` as the durable goal state. A goal is the stop condition, not a substitute for a plan.
- **Batch independent reads.** Use tool batching (`/batch`, parallel tool calls, or backgrounded shell reads) for independent searches, file reads, log collection, and docs lookups. Do not batch dependent steps or mutating commands that can race.
- **Keep supervised output static and bounded.** For long loops, gates, builds, watches, and tests: disable repainting where supported, redirect the full log, preserve the exit status, and inspect only bounded tails or targeted filters.
- **Delegate thinking, keep ownership.** Use native subagents/Task workers for broad research, codebase surveys, second opinions, review, and root-cause hypotheses. Treat them as read-only advisors unless your runtime explicitly gives them an isolated workspace. The lead agent makes the decision, edits files, runs the gate, and owns the result.
- **Keep writes serialized in this checkout.** Native workers are for thinking unless the runtime proves they have separate workspaces. Never let two workers edit the same checkout at once.
- **Use real capabilities only.** If a named feature does not exist in your runtime, do the closest safe thing with the tools you actually have; do not invent slash commands, tools, or worker APIs.

## Orchestration — spend the big model where it matters
When an orchestration preset is active, its routing contract sits at the top of your
instructions — follow it: it names your roles and their exact invocations. The shapes:
- **Native subagents** (whatever your runtime offers, plus any this repo commits under
  `.claude/agents/`) — deep thinking and mechanical work inside your session.
- **A read-only peer** (`coop-consult`, only when it's on PATH) — a different vendor
  with different blind spots. It analyses and reports; it never edits. Without it,
  skip peers — don't improvise a substitute.
- **A write-capable delegate** (`coop-delegate`, only when it's on PATH) — it may edit
  this worktree but never commits; runs are serialized. YOU review its `git diff`, run
  the gate, fix or revert what falls short, and make the commit yourself.
Credentials (accounts) and presets (orchestration recipes) are the human's to configure;
never edit credential stores from inside the box.

## The gate (fill this in for this repo)
`<format-check> && <the strictest build/typecheck this stack has> && <tests>`
The broad free command for a completed executable candidate. Relevant owner checks and review
must be green before each commit; record deferred broad proof before archiving a slice.
While editing, run the smallest check that exercises the changed owner and failure path.
Prose-only work needs its docs/rules checks, not runtime, race or provider matrices.
Unknown, shared foundation, build/toolchain or workflow inputs need broad proof.
Review alongside checks: one independent review for substantive work, two for consequential
architecture/security decisions, and self-review for spelling or specified mechanical edits.
If a step doesn't exist here
(no compiler, no formatter), drop it — don't substitute a weaker check for it.

## The contract
- A task is a **folder**, and its state is which directory it sits in under `.agent/tasks/`: `00_todo/` · `10_in_progress/` · `50_blocked/` · `99_done/` (the numeric prefix just sorts `ls` in lifecycle order; `coop tasks` prints the clean names). Moving the folder IS the state change: on the host use `coop tasks` (never a manual `mv`); inside a box — where `coop` isn't installed — use the box's `coop-tasks` tools (`tasks_claim`, `tasks_complete`, `tasks_block`, `tasks_release`, …), and move the folder yourself only in a box that has none. There is no status field and no fifth state.
- **Every folder in `00_todo/` is live**, except a task that waits on another task, its `not_before` time, or a host session: it is skipped until it can start. Add `needs_host: "<short reason>"` to `task.md` when continuing requires host-only access. A box records the handoff with `tasks_update_state` after preserving the prepared candidate and evidence, the exact pending checks in `state.md`, and the next action, then stops without claiming completion or a human decision. Resume in a host session; only the host removes `needs_host` when a box can continue. The loop picks the next eligible task from `00_todo/` and resumes one eligible task in `10_in_progress/`; `50_blocked/` is parked, `99_done/` is the archive. The queue is for READY work — including a simple task you discovered and can state in a line; only the genuinely large (work one iteration couldn't finish, or that needs a spec, a decision, or real scoping before anyone can start) goes in the backlog (`coop backlog add`; in a box: `tasks_propose`, kind backlog). When the call is close, it belongs in `00_todo/`.
- Claim a task with `coop tasks claim <id>` (in a box: `tasks_claim`; moves it to `10_in_progress/`) BEFORE you start it. A box's `tasks_claim` refuses `needs_host` tasks; host CLI claim remains allowed.
- In built-in loop and interactive agent boxes, the queue is read-only. Use `coop-tasks` to update notes and the checklist. Write to `tmp/`, `screenshots/` and `artifacts/` within an assigned or claimed task. Finish those writes before a handoff or task move. Use `tasks_get` for current host notes.
- **Tick subtasks as they finish.** Mark a subtask `- [x]` in `task.md` the moment its work lands (committed and checked), not at the end: `coop tasks` shows that count as the task's live progress, and a stale `0/N` reads as no progress.
- `coop tasks done <id>` (in a box: `tasks_complete`) only when relevant checks/review are green, the change is committed, and `state.md` has its final snapshot. Deferred broad proof stays explicit in the campaign ledger; closure must not claim it passed. In a private checkout, a saved completion request is pending. Do not poll or retry. The host checks after an editor turn or when a terminal session exits. Only report the task closed when the host confirms the move to `99_done/` or `tasks_get` shows `done`. The folder move is the final filesystem action; co:op atomically normalizes `Status` to `complete` and `Next action` to `none`, then removes `tmp/`. The queue is gitignored working state, not part of the commit. Never pass `--force`: it is the human's override for work they checked themselves; an open required check stays open, or the task is blocked.
- Blocked? `coop tasks block <id>`, then fill in its `decision.md` (the question, why it is blocked, options, your recommendation); in a box, `tasks_block` takes those four and writes it. When the user answers in an interactive box, call `tasks_unblock` with the task ID and their answer to return it to Todo. Never guess on a one-way door.
- One implemented task = one commit. A task already satisfied by existing work, or an investigation closed as could-not-reproduce / won't-fix, records an explicit evidence-backed no-change outcome instead of a fake commit. A human decision is blocked, not made by the agent. Spot unrelated work? → `coop tasks add` (in a box: `tasks_propose`, kind task), and the queue works it soon; only a genuinely large one → `coop backlog add` (in a box: `tasks_propose`, kind backlog). Either way, stay on the task you're on.
- **Stay on the branch you're given.** Never create, switch, or delete a git branch unless explicitly asked — commit onto the current branch. (co:op checks you out on a branch already; a new one strands your work where the human isn't looking.)
- **Tasks are self-contained.** A task's `task.md` gets read by a fresh agent after a compaction or in a new session — so it can't lean on prior chat, a past review, or memory not in the repo. Each states: the problem + context, acceptance criteria, an approach (or a `spec.md`), and its subtasks. If it can't stand on its own with just the BOOT files, it isn't ready for the queue.
- **In `coop loop`, work one task per iteration, then stop.** The loop re-invokes a fresh agent until `00_todo/` and `10_in_progress/` are empty — finishing the queue is the *loop's* job across iterations, not one agent draining it in a single run. (Interactive `/sweep` is the exception: it drains the queue in one session. Never stop during a /sweep while `10_in_progress/` has a task or `00_todo/` has one that can start; a task that waits on another task or on a future `not_before` time is skipped)

## The .agent/ working state
Durable working memory the BOOT protocol reads back. Knowledge (`kb/`, including
`kb/rules/`, plus `skills/` and `presets/`) and `project.yaml` are committed; the
working state (tasks, backlog) is local (git-ignored) so it never creates commit noise or merge
churn.
- `tasks/` — the work queue: one folder per task under `00_todo/`/`10_in_progress/`/`50_blocked/`/`99_done/`.
  See `tasks/README.md` for the layout and the per-task files (`task.md`, plus optional
  `spec.md`, `log.md`, `state.md`, `decision.md`, `screenshots/`, `artifacts/`, `tmp/`). `coop tasks`
  lists and moves them.
- `state.md` — a small, overwritten resume snapshot of the task in flight (status, what's
  done, the next action, traps), kept inside the in-progress task's own folder. The loop's
  working agent refreshes it at each checkpoint (before a commit / pause) and once more after the
  final commit, before the folder move that completes the task. co:op then normalizes the two
  lifecycle-owned fields, so the next iteration — a *different* agent resuming the same
  `10_in_progress/` task, or you after a review — resumes from the note instead of re-deriving it
  from the diff. Overwrite, not append (that's the task's `log.md`); never blanked by hand — it
  travels with the task to `99_done/`.
- Capture screenshots only when the UI visibly changes or the task explicitly asks for them.
  Skip screenshots for internal changes, tests, docs and ordinary command output.
  In `screenshots/<view>/` save `before.png` for an existing view and `v1.png` for the
  finished result at the same size, state and scroll position. A new view needs only
  `v1.png`. Keep earlier versions and use the next number for later revisions.
  Check that each view appears in the task's `screenshots` list in `coop status --json`
  when available. Only pictures in `screenshots/` appear in Tasks → Screens.
- `tmp/` · `artifacts/` — task-local working outputs with different lifetimes. Put disposable,
  resumable scratch work (including temporary worktrees and patches) in `tmp/`; it follows todo,
  in-progress, and blocked moves, then co:op removes it when the task reaches done. Keep UI captures
  in `screenshots/` and other lasting evidence in `artifacts/`. Both survive completion.
  A task folder cannot hold symbolic links: create virtual environments, node_modules and similar
  link-heavy trees under /tmp, not the task's tmp/.
- `tmp/attachments/` — directly under `.agent/`, not a task's `tmp/`: the files a person hands to an
  agent with a message, such as a screenshot or a log. The message names each one by its path from
  the checkout's folder, so read it there. They are not part of the work: never commit one, and copy
  what a task must keep into that task's `artifacts/`. A fork has its own `.agent/tmp/attachments/`,
  because its agent sees only the fork's folder.
- backlog — the genuinely LARGE: work one iteration couldn't finish, or that needs a spec, a
  decision, or real scoping before anyone can start (a big product idea, a design-heavy feature).
  Everything else you discover goes straight to `00_todo/` (`coop tasks add`; in a box:
  `tasks_propose`, kind task), NOT here — "it needs a design" is not a reason to park work you could
  state in a line, and when the call is close it goes in the queue. Kept as task folders in the
  `tasks/xx_backlog/` drawer via `coop backlog add` (in a box: `tasks_propose`, kind backlog). It lives
  OUTSIDE the lifecycle, so it's never auto-worked nor scanned by the Stop hook; `coop backlog
  promote <id>` moves an item into `tasks/00_todo/` (a folder move, not a rewrite) once it's ready and
  fleshed into a spec. Shipped or cancelled? `coop backlog rm <id>` — a shipped idea's record is its
  commits. The loop reads the lifecycle states only; per-task reasoning lives in each task's own `log.md`.
- `kb/` — the committed knowledge tree: descriptive subsystem notes, with normative taste rules
  under `kb/rules/`.
- `project.yaml` — the committed per-project config: a monorepo's `subprojects:` (each
  member keeps its own `tasks/`, backlog drawer included; every coop task command aggregates them,
  and the root queue holds work that spans members) and the `serve:` ports coop
  publishes so a dev server in the box is reachable from the host browser. When working
  inside a subproject, also honor its own `.agent/kb/rules/` and `AGENTS.md` if present.

## Skills
Use these workflow skills when present instead of hand-rolling: a short written plan for routine
specified work, `/spec` for non-obvious or cross-owner decisions, `/work` against relevant checks, `/sweep` to
drain `.agent/tasks/` unattended, `/investigate` to root-cause a failure before
fixing, `/verify-api` before calling anything you're not sure exists, and
`/review-board` for a thorough multi-hat review before landing. A fresh scaffold keeps them in
`.agent/skills/`; an existing real `.claude/skills/` remains the project-owned source instead.
Selected agent dirs (`.agents`, `.claude`, `.codex`, `.grok`) link to the established source.
For initial verification in a box, read `.agent/skills/coop-setup/SKILL.md`.
If that file is absent, read `.agent/kb/coop-setup.md` instead.

## Taste
Every correction from me becomes a rule the same day: fix it, record it in
.agent/kb/rules/, sweep the codebase for siblings, and graduate it into a lint/hook
when it's mechanically checkable.
