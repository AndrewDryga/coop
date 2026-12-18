---
name: shell-guards-fail-closed
description: "a shell guard checks every command's status and fails CLOSED on ambiguity; a script that fails open says so in its header"
scope: agent-workflow
sources: [.agent/skills/sweep/queue-guard.sh, internal/scaffold/templates/skills/sweep/queue-guard.sh, internal/scaffold/queue_guard_test.go, internal/tasks/sweep_guard_test.go, .claude/hooks/commit-gate.sh, install.sh, install_test.go, Makefile]
check: "go test ./internal/scaffold -run TestSweepQueueGuard"
updated: 2026-12-18
---

# A shell guard fails closed, and says which way it fails

A GUARD is a script whose exit status decides whether it is safe to stop or proceed — the sweep's
Stop hook is the one this repo ships. In a guard, every command's status is captured and checked,
and anything ambiguous exits non-zero with a diagnostic naming what to fix. Three shell idioms turn
a failure into a confident "nothing found", so a guard may not use them:

- `cmd 2>/dev/null` in a command substitution — the error vanishes and the empty result reads as "no
  work left". Redirect only where the status is separately checked.
- `find … | wc -l` — the pipeline's status is `wc`'s, which always succeeds; a `find` that failed
  counts as `0`.
- `<(…)` process substitution — the inner command's status never reaches the enclosing shell.

A script that deliberately fails OPEN is fine — it must say so in its header, the way
`.claude/hooks/commit-gate.sh`'s header comment does ("Fails open."), so nobody mistakes it for a
guard.

**Why:** the sweep guard shipped fail-open and released the agent while work remained. `7fd8150`
(2026-07-14) shows the exact before/after: `paths=$(coop tasks queues 2>/dev/null)` swallowed a
failing `coop` and then `[ -n "$paths" ]` treated the empty string as "no queues", and
`n=$(find … 2>/dev/null | wc -l)` counted a failed `find` as zero — a discovery or count failure
silently ended the sweep with tasks still in `00_todo/`. A guard that cannot tell "nothing to do"
from "I could not look" is worse than no guard: it reports success either way.

**How to apply:**
- Capture, then branch: `out=$(cmd) || { echo "…; refusing to stop." >&2; exit 2; }`. Count by
  reading lines, not by piping to `wc`.
- `set -e` does not stop on a non-final `&&` operand. If success output follows `build && check`,
  explicitly handle both failures so a failed build cannot fall through to "Done".
- Say what to fix in the diagnostic. "Sweep queue guard cannot count `<path>`; refusing to stop" is
  actionable; a bare non-zero exit is not.
- Reject the shapes you cannot verify (a symlinked queue root, an unreadable configured path) rather
  than skipping them quietly.
- Both copies of the guard — this repo's `.agent/skills/sweep/` and the scaffold template shipped by
  `coop init` — must stay identical; `TestSweepQueueGuard` runs the template one, including its
  "configured discovery failure fails closed" and "count failure fails closed" subtests, and asserts
  the canonical copy is byte-identical first — otherwise it proves a guard that does not run.
- Every tracked `.sh` is linted by `make shellcheck`, which takes its file list from `git ls-files`:
  a new shell file is covered the moment it is tracked, and an empty list fails the target instead of
  passing by checking nothing.

Related: [[fix-the-bug-not-the-feature]] (a guard that keeps firing is fixed at the cause, never by
loosening it) and [[static-bounded-supervision]].

## Changelog
- 2026-11-28 — a box has no coop, so the guard still counted every todo task there, while the box's
  `tasks_claim` refuses one before its `not_before` time: the sweep could neither finish it nor
  stop. Where coop cannot print the waiting list, the guard now reads the task.md front matter
  itself, which replaces "never reads task.md itself" below, and fails closed at every step: it
  skips a task only for a closed front matter whose `not_before:` is RFC 3339 in shape (so "next
  tuesday", which GNU `date -d` reads but co:op does not, counts) and that `date -d` reads as later
  than `date +%s`. A missing `date`, a failed parse or a non-number counts the task, and `waits_on`
  always counts. Both copies stay byte-identical. TestSweepQueueGuard's "no coop reads not_before
  itself" subtest runs the guard with coop off PATH, against a stub `date` and, where one exists,
  a real GNU date.
- 2026-11-28 — the guard counted every todo task, so one that cannot start yet (it waits for another
  task, or for its `not_before` time) held a sweep that could neither finish nor block it. It now
  reads `coop tasks queues --waiting`, which applies the loop's own wait rule in Go, and never reads
  task.md itself. A coop that cannot print that list (an older one) leaves it empty, so every todo
  task counts (still closed), and a wait nothing will meet is not listed. Swept both copies and the
  commit hook for other places that read task state by hand: none. Added the "waiting todo tasks"
  subtest to TestSweepQueueGuard, and TestSweepQueueGuardLeavesWaitingTasksAlone in internal/tasks
  runs the guard against what the Go code prints.
- 2026-11-17 — the guard scraped the human `coop tasks ls` listing for claims, so a fork's task and a
  running loop's lease still counted as actionable and held a sweep it could not satisfy. It now
  reads `coop tasks queues --held`, which applies the ownership rules in Go (fork, live lease,
  another live agent's claim; coop checks its own ancestry for the sweeping agent's claim). A coop
  that cannot list held tasks leaves the list empty, so every task counts (still closed). The
  listing test is now TestSweepQueueGuardReadsHeldTasks, beside TestHeldTaskFoldersApplyClaimsOwnershipRules.
- 2026-11-07 — the sweep queue guard parsed claims with a pattern for an old `coop tasks ls` layout, so
  it counted every claimed task (it still failed closed, but held a sweep on another live agent's
  work). It now pairs each `claimed by X (PID N)` line with the ID below it. A claim from another system
  counts, since its PID cannot be checked. internal/tasks TestSweepQueueGuardReadsClaimsFromTheListing
  runs the guard against the real listing, so the layout cannot drift from it unnoticed.
- 2026-10-17 — named commit-gate.sh's header comment and `baseDockerfileTemplate` (the entrypoint
  heredoc) instead of line numbers.
- 2026-09-21 — full offline installer execution reproduced `build && doctor` falling through to
  success after a failed build. Both phases now fail explicitly and retain the installed binary
  with recovery guidance. Swept executable build/doctor chains: only install.sh had this shape;
  other matches are user command examples. Root TestInstallSetupOutcome covers failure and success.
- 2026-08-10 — created, promoting the `kb/inbox/shell-guards-fail-closed.md` draft that `7fd8150`
  left behind (its sibling became [[hermetic-git-tests]]). **Swept every shell surface in the
  repo:** 4 `.sh` files plus the box entrypoint heredoc (`baseDockerfileTemplate` in
  internal/box/image.go). **0 violations.** Two are the guard itself
  (`.agent/skills/sweep/queue-guard.sh` and its scaffold template — byte identical, both fail closed
  on discovery and count failures since `7fd8150`); `install.sh` runs `set -eu` with no `wc`
  pipeline or process substitution; `.claude/hooks/commit-gate.sh` is the documented fail-open
  exception; the box entrypoint's best-effort steps (`|| true` on purpose) are not guards, so
  the rule does not reach it. The rule is therefore PREVENTIVE — it holds the fix in place rather
  than describing a live mess. Two gaps found and reported for the queue: `make shellcheck` lints
  `install.sh` only (neither guard copy nor the commit hook), and nothing pins the two guard copies
  byte-identical.
- 2026-08-10 — **both gaps closed.** `make shellcheck` now lints every tracked `.sh`
  (`git ls-files '*.sh'`, 4 files: the installer, both guard copies, the commit hook) and fails
  closed on an empty list. The widened lint found exactly one real defect, in the newly-covered
  `.claude/hooks/commit-gate.sh`: `gofmt -l $go_files` (SC2086) word-split a staged path containing
  a space, so `gofmt` was handed nonexistent filenames, printed nothing to the captured stdout, and
  the hook exited 0 — **an unformatted file walked straight through the gate** (verified against the
  old script: exit 0 where the fixed one exits 2). Fixed by collecting the paths into a bash array
  and quoting the expansion; the hook still fails open, as its header says, but it no longer misses
  what it was asked to check. Both guard copies were already shellcheck-clean.
  The second gap was **misdiagnosed by the sweep above**: `TestSkillsTemplatesMatchCanonical` has
  been pinning the whole `templates/skills/` tree byte-identical to `.agent/skills/` in both
  directions all along — proved by mutating a copy and watching it fail — so no second comparison
  test was added. What was missing is that the property is only *incidental* there: `TestSweepQueueGuard`
  exercises the embedded template while the Stop hook it asserts runs the canonical copy, so the
  identity check now also lives in that test as the precondition it is.
- 2026-08-29 — applied the same fail-closed rule to the fresh installer: a missing release checksum
  file, absent SHA-256 tool, missing asset entry, or digest mismatch now stops before extraction.
  Added the installer and its focused tests to this card's sources; its root-package tests run in
  the normal gate. Cosign remains an optional publisher-authentication layer, not a reason to skip
  the required digest.
