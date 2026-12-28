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
- **Fix the bug, not the feature.** Root-cause first (`/investigate`); removing or degrading the feature is never a bug fix without the human's explicit sign-off.
- **Readable, no bloat.** Match the surrounding style; delete more than you add; no knobs nobody asked for; comments say *why*, not *what*.
- **Boy-scout rule.** Fix a small, safe, on-topic mess as you pass through. A separate fix worth doing goes to the QUEUE (`coop tasks add`; in a box: `tasks_propose`, kind task), so the loop takes it soon; the BACKLOG (`coop backlog add`; in a box: `tasks_propose`, kind backlog) takes only the genuinely large — work one iteration couldn't finish, or a spec-sized idea a human must scope first. Close call? Queue it. Never smuggle an unrelated change into the commit.

## Use the agent stack
- **Set the objective.** For anything longer than a quick answer, set the runtime's persistent goal/tracker if it exists (`/goal` or equivalent), and keep it current. If your agent does not have that feature, use `.agent/tasks/` as the durable goal state. A goal is the stop condition, not a substitute for a plan.
- **Finish the requested outcome.** When the human asks for full implementation, verified substeps are progress checkpoints, not stopping points. Continue through the requested integration, review, tests, and docs; pause only for a genuine blocker or a decision requiring new authority. See `.agent/kb/rules/requested-outcome-controls-stopping.md`.
- **Batch independent reads.** Use tool batching (`/batch`, parallel tool calls, or backgrounded shell reads) for independent searches, file reads, log collection, and docs lookups. Do not batch dependent steps or mutating commands that can race.
- **Keep supervised output static and bounded.** For long loops, gates, builds, watches, and tests, follow `.agent/kb/rules/static-bounded-supervision.md`: disable repainting where supported, redirect the full log, preserve the exit status, and inspect only bounded tails or targeted filters.
- **Delegate thinking, keep ownership.** Use native subagents/Task workers for broad research, codebase surveys, second opinions, review, and root-cause hypotheses. Treat them as read-only advisors unless your runtime explicitly gives them an isolated workspace. The lead agent makes the decision, edits files, runs the gate, and owns the result.
- **Keep writes serialized in this checkout.** Native workers are for thinking unless the runtime proves they have separate workspaces. Never let two workers edit the same checkout at once.
- **Use real capabilities only.** If a named feature does not exist in your runtime, do the closest safe thing with the tools you actually have; do not invent slash commands, tools, or worker APIs.

## Orchestration — spend the big model where it matters
When you lead a session here, you orchestrate: plan, decompose, synthesize, make the final
calls, and keep your own context lean by delegating. This repo's roles live in the
**frontier preset** (`.agent/presets/frontier/preset.yaml`) — under it, route by the nature
of the work:
- **thinker** (read-only) — reasoning-heavy phases:
  architecture calls, complex or intermittent bugs, security, code review, a pre-commit
  check. Ask with a self-contained prompt: `coop-consult thinker --fresh "…"`; it returns
  a conclusion, you act on it.
- **critic** (read-only) — a second critical opinion on plans, tradeoffs, and
  one-way doors. Same shape:
  `coop-consult critic --fresh "…"`.
- **fast** (write-capable) — mechanical, fully-specified work:
  boilerplate, bulk edits, test scaffolding, repo surveys. Run it via `coop-delegate fast`;
  it never commits — you review its diff, gate, and commit.
- **High-stakes decisions:** task the thinker AND the critic on the same problem in
  parallel, without showing either the other's answer, then synthesize the best of both.
Outside the preset (no `coop-consult`/`coop-delegate` on PATH), don't improvise substitutes:
use whatever subagent types your runtime actually offers for the same split — reasoning vs
mechanical — and skip peers. The single-writer rule above still holds: advisors and peers
think; you edit, gate, and commit.

## The gate
Start locally with `make check-local SCOPE=<owner>`: rules, docs, agent, runtime, sessions,
tasks, connector or cli. It names the checks it runs; missing/unknown scope falls back to
`make check`. Use a focused `go test ... -run ...` while editing a known boundary.
Cross-cutting inputs (modules, toolchains, build tags, shared foundations, harnesses or workflows)
need broad proof, not a guessed narrow owner.

`make check` is the broad free gate: lint, ShellCheck, builds, vulnerability scan, generated
docs, tool tests, rules, scripted-process tests and the unit tests under the race detector. Run it
once on the completed executable candidate, not after each small edit. In `coop loop` the candidate
is the whole run: each task's worker runs only `make check-local SCOPE=<owner>` and the focused
tests its task names, and the final review sends the run's last task back once to run `make check`
on the finished tree; a task that says "make check" is met by that run. CI uses the same Make-owned
checks and also runs the unit tests plain. Live provider calls are explicit and never a release
prerequisite. Prose-only changes use their actual owner.

Review alongside checks. One independent reviewer is enough for substantive routine changes;
use two for consequential architecture/security decisions. Spelling and fully specified
mechanical edits need a self-review, not a heavyweight board. Keep a durable final-proof ledger
when batching: a green slice is not proof that deferred checks passed.

## The contract
- A task is a **folder**, and its state is which directory it sits in under `.agent/tasks/`: `00_todo/` · `10_in_progress/` · `50_blocked/` · `99_done/` (the numeric prefix just sorts `ls` in lifecycle order; `coop tasks` prints the clean names). Moving the folder IS the state change: on the host use `coop tasks` (never a manual `mv`); inside a box — where `coop` isn't installed — use the box's `coop-tasks` tools (`tasks_claim`, `tasks_complete`, `tasks_block`, `tasks_release`, …), and move the folder yourself only in a box that has none. There is no status field and no fifth state.
- **Every folder in `00_todo/` is live**, except a task that waits on another task or on its `not_before` time: it is skipped until it can start. The loop picks the next from `00_todo/` and resumes one already in `10_in_progress/`; `50_blocked/` is parked, `99_done/` is the archive. The queue is for READY work — including a simple task you discovered and can state in a line; only the genuinely large (work one iteration couldn't finish, or that needs a spec, a decision, or real scoping before anyone can start) goes in the backlog (`coop backlog add`; in a box: `tasks_propose`, kind backlog). When the call is close, it belongs in `00_todo/`.
- Claim a task with `coop tasks claim <id>` (in a box: `tasks_claim`; moves it to `10_in_progress/`) BEFORE you start it.
- In built-in loop and interactive agent boxes, the queue is read-only. Use `coop-tasks` to update notes and the checklist. Write to `tmp/`, `screenshots/` and `artifacts/` within an assigned or claimed task. Finish those writes before a handoff or task move. Use `tasks_get` for current host notes.
- **Tick subtasks as they finish.** Mark a subtask `- [x]` in `task.md` the moment its work lands (committed and checked), not at the end: `coop tasks` shows that count as the task's live progress, and a stale `0/N` reads as no progress.
- `coop tasks done <id>` (in a box: `tasks_complete`) only when the relevant checks and review are green, the change is committed, and `state.md` has its final snapshot. Batched broad proof stays explicit in the campaign ledger until it passes; task closure must not claim it passed. In a private checkout, a saved completion request is pending. Do not poll or retry. The host checks after an editor turn or when a terminal session exits. Only report the task closed when the host confirms the move to `99_done/` or `tasks_get` shows `done`. The folder move is the final filesystem action; co:op atomically normalizes `Status` to `complete` and `Next action` to `none`, then removes `tmp/`. The queue is gitignored working state, not part of the commit. Never pass `--force`: it is the human's override for work they checked themselves; an open required check stays open, or the task is blocked.
- Blocked? `coop tasks block <id>`, then fill in its `decision.md` (the question, why it is blocked, options, your recommendation); in a box, `tasks_block` takes those four and writes it. When the user answers in an interactive box, call `tasks_unblock` with the task ID and their answer to return it to Todo. Never guess on a one-way door.
- One implemented task = one commit. A task already satisfied by existing work, or an investigation closed as could-not-reproduce / won't-fix, records an explicit evidence-backed no-change outcome instead of a fake commit. A human decision is blocked, not made by the agent. Spot unrelated work? → `coop tasks add` (in a box: `tasks_propose`, kind task), and the queue works it soon; only a genuinely large one → `coop backlog add` (in a box: `tasks_propose`, kind backlog). Either way, stay on the task you're on.
- **Tag the commit with its task.** End the commit message with a `Coop-Task: <id>` trailer (the id is the task's folder name), so the host can bind the commit to its task — the linchpin for resuming correctly after a crash between commit and folder-move, and for reconciling the queue after a fork merge. A loop box gets this instruction in its prompt; on the host, add it yourself. A loop binds exactly one commit per task. Outside a loop, a follow-up commit for the same task may carry the trailer too: `coop tasks done` still closes the task, and refuses only while a loop runs or a final review waits on that task. A review that waits on an earlier task does not hold the close back. A task a final review or a person reopened is the exception: its fix is one commit without the trailer. If a fix already carries that trailer, a person can accept exactly one such post-review repair with host `coop tasks unblock`. The review keeps its hold and checks both commits.
- **Stay on the branch you're given.** Never create, switch, or delete a git branch unless explicitly asked — commit onto the current branch. (co:op checks you out on a branch already; a new one strands your work where the human isn't looking.)
- **Hands-off destroyers — human-only, never run unattended.** `coop update` (replaces the running binary and reaps supervised boxes), `coop fork rm`/`coop fork merge --force`, and `coop tasks rm` destroy state or processes with no undo. A loop or sweep must never invoke them — they're the human's call.
- **Tasks are self-contained.** A task's `task.md` gets read by a fresh agent after a compaction or in a new session — so it can't lean on prior chat, a past review, or memory not in the repo. Each states: the problem + context, acceptance criteria (including what does NOT count as done — the near-miss to reject, not just the target), an approach (or a `spec.md`), and its subtasks. If it can't stand on its own with just the BOOT files, it isn't ready for the queue.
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
- `kb/rules/` — the taste knowledge base, NORMATIVE ("do X, not Y") (committed). Same shape and
  discipline as `kb/`: read `kb/rules/README.md`'s index at boot, open a rule only when your change
  touches its `scope` (a full audit like `/review-board` is the deliberate exception). Every card
  carries `sources`, `updated`, and a `check:` — the command that fails on a violation, or `none`
  when only review catches it, so `grep -l 'check: none' .agent/kb/rules/*.md` is the standing list of
  rules nobody has mechanized yet. `make rules-check` gates the cards themselves.
- `kb/` — the DESCRIPTIVE knowledge base (committed): subsystem maps, cross-cutting traps, and
  gotchas the code doesn't obviously carry. A SELF-IMPROVING wiki you maintain directly — no inbox,
  no human gate. Read `kb/README.md`'s index at boot; open a card only when your task touches its
  subsystem (never bulk-load — that scoping is also the safety rail). When a task teaches you
  something non-obvious about a subsystem, add or update its card in the SAME commit; keep it tidy
  as it grows (group into per-subsystem subfolders, keep the index current). Every card carries an
  `updated` date, its `subsystem`, the `sources` it maps, and a small changelog, so staleness shows;
  on pass-through, re-verify a card against its `sources` and bump it — or delete it if it's drifted
  (a card that contradicts the code is worse than none). See `kb/README.md` for the card format;
  `make rules-check` gates these cards too (frontmatter, index pairing, `sources:` still existing).
- `project.yaml` — the committed per-project config: a monorepo's `subprojects:` (each
  member keeps its own `tasks/`, backlog drawer included; every coop task command aggregates them,
  and the root queue holds work that spans members) and the `serve:` ports coop
  publishes so a dev server in the box is reachable from the host browser. When working
  inside a subproject, also honor its own `.agent/kb/rules/` and `AGENTS.md` if present.

## Skills
Use the workflow skills instead of hand-rolling: a short written plan for routine specified work,
`/spec` for a non-obvious or cross-owner change, `/work` to execute it against relevant checks, `/sweep` to
drain `.agent/tasks/` unattended, `/investigate` to root-cause a failure before
fixing, `/verify-api` before calling anything you're not sure exists,
`/review-board` for a thorough multi-hat review before landing, `/rules-propose` to
mine the repo's own history for taste nobody wrote down, and `/release` to
cut a versioned, tagged release. They live once in
`.agent/skills/`; each agent's dir (`.claude`, `.codex`, `.agents`) symlinks to it.

## Taste
Every correction from me becomes a rule the same day: fix it, record it as a card in
`.agent/kb/rules/` (format + protocol in its README), sweep the tree for siblings and write what
you found in the card's changelog, and graduate it into a lint/hook when it's mechanically
checkable — then put that command in the card's `check:`. A rule that has never been run
against the tree is a hypothesis; a `check:` you can't run is worse than `none`.
