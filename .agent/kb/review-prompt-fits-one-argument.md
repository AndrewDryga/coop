---
name: review-prompt-fits-one-argument
description: a review prompt reaches its box as one program argument, which Linux caps at 131071 bytes; what the prompt bounds, what it never leaves out, what it drops whole, and how a review that still does not fit runs in parts
subsystem: loop
sources: [internal/loop/prompts.go, internal/loop/changes.go, internal/loop/review_packet.go, internal/loop/loop.go, internal/loop/report.go, internal/loop/util.go, internal/cli/loop_cmd.go, internal/agent/codex.go, internal/agent/claude.go, internal/box/argument_limit.go]
updated: 2026-12-29
---

Every agent takes its headless prompt as one program argument (`Headless`, `HeadlessSession`), and
a Linux box refuses an argument of 131072 bytes or more with `argument list too long`. Measured
with a real box (aarch64, 4096-byte pages): 131071 bytes start, 131072 do not. The limit is per
argument, in bytes, and a reviewer that cannot start fails every retry the same way.

`box.CheckArguments` refuses such an argument in `box.Run`, so every launch fails before a box starts,
and `coop run` and agent launches check what was typed before a private checkout exists. A prompt
co:op builds must fit by itself: a work prompt quotes at most 32 KB of a person's feedback and
48 KB of decision answers (`fittingAnswers`, a share per source, so a box's text cannot push out
the person's), and desktop drafts take 64 KB. Editor and remote session prompts travel as ACP
messages on stdin. `coop-consult` hands a peer a prompt over the limit on stdin or in a
file ([provider-consult-e2e](provider-consult-e2e.md)); `coop-delegate` still uses an argument, capped at 96 KB.

A final review resumed on a long-lived queue covers every commit since its saved base, most of it
other work. One real range (Emisar, 2026-11-27) held 196 commits, 133 tasks and 1608 files: its
diffstat was 99 KB, its task entries 41 KB, and the prompt about 162 KB. Four launch attempts
failed over three and a half hours before any review ran.

So the prompt is bounded in bytes (`reviewPromptLimit`, 120 KB) in two steps:

- `reviewBlock` knows the tasks under review this pass (the final review's subjects, the final
  checks' pending tasks). Their entries and gate warnings always appear. The other tasks of the
  range and the diffstat stop at their budgets (`reviewOtherTasksBudget`, `reviewStatBudget`), each
  with a line saying how many were left out and the `git` command that lists them, and one line
  still names the gate files that unlisted tasks edited. One commit subject or path, which a box
  wrote, is cut to `reviewFieldColumns`. The packet's budget is in bytes too, and its commit diff
  starts with the subjects' commits, then the commits bound to no task (a reopened subject's
  rework is one).
- `seedReviewPrompt` then guarantees the whole: when the prompt still would not fit, a block with a
  stand-in (the review packet, then the between-audit evidence) is left out whole and replaced by
  a line saying where the reviewer finds the same facts. A block is never cut, because its own
  markers must stay paired: a cut once left the response format inside an open untrusted block.
  The instructions, the subjects, the change block and the response format are never left out.
- When those do not fit, the final review round and the final checks run in parts.
  `reviewStage.split` first measures the instructions every part repeats: the prompt for a part
  whose one task changed nothing (an empty ID names no task), without the host-built context. Every
  real part is longer, so when that alone is over the limit no part is measured. Otherwise
  `reviewParts` splits the subjects, in task-ID order, into the fewest runs of consecutive
  subjects, sizes differing by at most one, whose smallest prompt fits, and stops at once at a
  part of one subject that does not. `reviewStage.floor` builds the smallest prompt with every
  optional block at its stand-in and the packet already left out, so sizing several part counts
  reads no files and no history, and a part that fits there builds a prompt that fits. Each part is
  one reviewer with its own receipt; the round rules are in signoff-scope-is-run-anchored.md. A
  one-part prompt is byte-identical to the prompt before parts
  (`TestReviewPartsOfAStageThatFitsKeepItsPrompt`).
- The stage splits what is left again before every part, because a later part's prompt grows with
  what the earlier parts did (a reopened task adds its line to each prompt after it). A part
  planned at the limit then no longer fit, and the banners read "Part 1 of 2", "Part 2 of 3". So a
  first split leaves `reviewSplitReserve` (4 KB) free in each part, and a later split keeps the
  count the last one planned (`split`'s `planned`, `evenParts`) while those parts fit the full
  limit. The total grows only when they do not. When even a part of one task cannot leave the
  reserve, the first split uses the full limit
  (`TestReviewPartsKeepThePlannedCountWhenLaterPromptsGrow`).

When the instructions alone, or one subject alone, do not fit, no box starts and the pending review
stays recorded (`reviewPromptTooLong`). The final review stops the run, the final checks report the
work unverified, and a between audit (one subject) counts as a review that could not run. The
message gives the size, rounded up to whole KB so it never reads as the limit, and how much of it
is `signoff.prompt` or `verify.prompt` with its `{loop.*}` variables filled in. A resumed review
uses its stored prompts, so editing `.agent/loop.yaml` does not shorten it. When a shorter project
prompt can fit (`shorterPromptFits`: the prompt is part of it, and the rest fits without it), the
message names `<continue> --reread-prompts` (a local loop only; `rereadRows`). With
`RunSpec.RereadReviewPrompts`, a `split` that fails that way swaps in the prompt loaded from
`.agent/loop.yaml` (`currentSignoff`/`currentVerify`; `rereadsPrompt`) and splits again, for this
run only; a blank `verify.prompt`, which is required, never replaces the stored one. The stored plan
is not rewritten: every record of a cohort must agree on the whole plan, so rewriting them is not
crash-safe, and a later run without the option fails the same way. The CLI refuses the option
without a terminal (`.agent/loop.yaml` is a file the reviewed tasks can edit) and beside `--detach`
(`TestLoopReportsUsageBeforeRuntimeDiscovery`). A fork's loop has no such option
(`TestRereadsPromptOnlyWhereAShorterPromptCanFit`, `TestProviderScriptedLoopRereadPrompts...`).

Sizes, measured 2026-12-11 with one commit per task, 55-character task IDs, four files each and no
`signoff.prompt`: about 24 KB plus about 630 bytes per subject (160 of subject line, 205 of
response-format line, 260 of change-block entry), so one prompt holds about 155 such subjects. A
task of the range outside the part costs only its change-block entry, and those stop at
`reviewOtherTasksBudget`. 300 subjects with longer paths split into three parts of 100 at about
98 KB each (`TestReviewPartsSplitARoundTooLargeForOnePrompt`).

Traps: `truncate` counts terminal columns, and a column can be four bytes, so anything bound for
a byte limit uses `truncateBytes`. The work prompt of an ordinary iteration goes the same way and
has no bound of its own. `{loop.tasks}` in `signoff.prompt` or `verify.prompt` names every task of
the range in every part, so it does not shrink with the part: a range of a few thousand tasks with
`{loop.tasks}` cannot be split below the limit. A floor measures a left-out block by its stand-in
text, not as empty, because `seedReviewPrompt` leaves out only a block that has text.

The fork candidate review (`forkCandidateReviewPrompt`) has no optional context and does not go
through `seedReviewPrompt`; `candidateStage.split` measures its instructions the same way (with no
queue) and splits its tasks with `reviewParts`, the prompt itself being the floor. A fork gives each
task its own projection queue (`.coop/task-executions/<32 hex>/<32 hex>/tasks` in the fork
workspace), and the prompt's Context line lists the queues, so a part names only its own tasks'
queues (`candidateStage.build`); one part names them all, as before. A 55-character task ID costs
about 265 bytes (60 of list line, 205 of response-format line) plus its queue path, about 400 bytes
in a fork, so one prompt holds about 290 such tasks.

Its parts run in one process and nothing is stored between them: findings of every part go to the
fork controller together after the last part, approval needs every part to pass, and a part that
stops ends the review with its error and nothing recorded, so the next run reviews every part again.
`AuthorizeForkCandidateReview` checks HEAD, tree and every assignment after the last part, which
covers the gaps between parts. Its `signoff.prompt` is read from the fork's `.agent/loop.yaml` at
each run, not stored, so its too-long failure shows `Continue:`
(`TestCandidateReviewTooLargeForOnePromptRunsInParts`, `...PartNamesOnlyItsOwnQueues`,
`...RefusesInstructionsTooLargeForAnyPart`).

## Changelog
- 2026-12-29 — `box.CheckArguments` refuses a too long argument before any box starts, and decision
  answers are bounded (task 2026-12-28-a-long-inline-coop-run-bash-c-command-printed-no). 182005
  bytes in one `coop run` argument had printed only `argument list too long`.
- 2026-12-13 — a later split keeps the planned part count and a first split leaves a reserve (task
  2026-12-12-keep-final-review-part-totals-consistent-when-th). Cause found in the scripted suite: with
  twelve tasks 190 bytes under the limit, a reopen in part 1 pushed part 2 over it.
- 2026-12-12 — `coop loop --reread-prompts` gives a pending review whose stored prompt does not fit
  the one in `.agent/loop.yaml` for one run, and the too-long failure names it (task
  2026-12-11-give-a-pending-final-review-whose-instructions-a).
- 2026-12-11 — the fork candidate review runs in parts too (task
  2026-12-11-bound-the-fork-candidate-review-prompt-like-the); one outcome after the last part,
  nothing stored between parts, and a part names only its own tasks' projection queues (the review
  found the queue list did not shrink with the part).
- 2026-12-11 — a review that does not fit runs in parts (task
  2026-11-27-review-a-cohort-too-large-for-one-prompt-in-seve); sizes from the task's spec and its
  unit test. The instructions are measured first, and the failure names what does not fit and no
  command.
- 2026-11-27 — created with the bound (task 2026-11-27-bound-the-final-review-prompt-when-resuming-a-lo);
  the limit measured with `docker run` on a local box image, the sizes on the saved Emisar range.
