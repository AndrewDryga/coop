---
name: review-prompt-fits-one-argument
description: a review prompt reaches its box as one program argument, which Linux caps at 131071 bytes; what the prompt bounds, what it never leaves out, and what it drops whole when it would not fit
subsystem: loop
sources: [internal/loop/prompts.go, internal/loop/changes.go, internal/loop/review_packet.go, internal/loop/loop.go, internal/loop/util.go, internal/agent/codex.go, internal/agent/claude.go]
updated: 2026-11-27
---

Every agent takes its headless prompt as one program argument (`Headless`, `HeadlessSession`), and
a Linux box refuses an argument of 131072 bytes or more with `argument list too long`. Measured
with a real box (aarch64, 4096-byte pages): 131071 bytes start, 131072 do not. The limit is per
argument, in bytes, and a reviewer that cannot start fails every retry the same way.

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
  The instructions, the subjects, the change block and the response format are never left out. If
  they do not fit by themselves, no box starts and the pending review stays recorded: the final
  review stops the run, the final checks report the work unverified, and a between audit counts
  as a review that could not run. Only hundreds of tasks in one review get there, and a resumed
  review uses its stored prompts, so editing `.agent/loop.yaml` does not shorten it.

Traps: `truncate` counts terminal columns, and a column can be four bytes, so anything bound for
a byte limit uses `truncateBytes`. The work prompt of an ordinary iteration goes the same way and
has no bound of its own.

## Changelog
- 2026-11-27 — created with the bound (task 2026-11-27-bound-the-final-review-prompt-when-resuming-a-lo);
  the limit measured with `docker run` on a local box image, the sizes on the saved Emisar range.
