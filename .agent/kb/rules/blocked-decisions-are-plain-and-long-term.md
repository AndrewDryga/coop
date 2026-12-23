---
name: blocked-decisions-are-plain-and-long-term
description: a decision.md says in plain English why the task is blocked and what to decide, and recommends the option best for the product long term
scope: agent-workflow
sources: [.agent/tasks/README.md, internal/tasks/channel.go, internal/tasks/cmd.go, AGENTS.md]
check: none
updated: 2026-12-23
---

# Write each blocked decision in plain English and recommend the long-term pick

A `decision.md` is read by the human, often several in a row and without the code open. Write it
so they can answer it in one pass:

- `# Decision:` is a real question in plain words, not the task title with a question mark.
- **Why it is blocked:** what happened and why an agent cannot go on, in two or three sentences.
- **The decision:** the one thing the human must choose or do. A request written by
  `coop tasks block --question … --why …` or the in-box `tasks_block` tool has no such line: its
  question is the heading.
- **Options:** what each one means for the user or the product, cost included, as
  `<short name>: <consequence>`. co:op letters them in order (`- **A.** …`); in a file you write by
  hand, letter them the same way. Drop an option the evidence has already ruled out instead of
  offering it.
- Each option shows its tradeoff on one small, real case the human would recognise ("your laptop
  holds four boxes, so about 1.2 GB more"), not only as an abstract consequence.
- Simple English throughout: short sentences and everyday words. The heading is the first thing the
  human sees, in a system notification, so it must make sense with nothing else beside it.
- **Recommendation:** one line that starts with the letter of the option that is best for the
  product in the long term (`A. …`), then why. When that option is large, say so and name the small step to take now. Never recommend
  an option only because it is quick.

Leave out internal names the human would not know: function names, line numbers, commit ids,
fixture numbers, option letters with no meaning. Keep a command, path or quoted text when the human
has to run, find or approve it. Check the facts are still current before writing (a push, a count,
a CI run): a question the repo has already answered is closed with that evidence, not asked.

**Why:** the owner asked for simple language in decisions twice on 2026-09-19, and on 2026-10-17
asked that every blocked task say why it is blocked, what decision is needed from them, and which
option is best for the product long term. A sweep that day found decisions dense with internal
names, two asking for a push that had already happened, and one recommending against the owner's
recorded wish for short release notes. On 2026-11-03 agents had written notes such as
`pending owner direction` on two Resolution lines, and the owner took one of those questions for
finished.

**How to apply:** keep the `**Blocks:**`, single-line `**Recommendation:**` and `**Resolution:**`
lines that `coop tasks decisions` reads. The `**Resolution:**` line belongs to the person answering:
leave its placeholder alone, even to say the task is still waiting. co:op asks again when the line
opens with a word like pending, awaiting or TBD, but anything else there reads as the human's answer,
and the loop's preflight can send the task back to work on it. Details an agent needs to resume go in
log.md and state.md, not decision.md. Related: [[cli-text-is-plain-english]].

## Changelog
- 2026-12-23 — the worked example in both task READMEs broke this card (no example per option,
  terms only the code uses). It is now a plain Git hooks decision, and an option also says what it
  does not cover.
- 2026-12-22 — the owner found the decisions "hard to read and understand" from the desktop
  notification and asked for simple English and a practical example of each tradeoff. Both task
  READMEs, the `tasks_block` tool text and this card now ask for it. Not swept: the open decisions
  were written before this and are the owner's to answer as they are.
- 2026-12-13 — co:op letters the options of every decision it writes (`- **A.** …`), and
  `coop tasks block` and `tasks_block` refuse a recommendation that does not start with one of
  those letters: the desktop app offers the options and the recommended one as answers. Two
  decisions open that day had recommendations such as "Yes, once there is more free disk" that
  named no option. Swept co:op's own decisions: the review, wait and stale-audit ones now name
  their option; the completion-repair and review-dispute ones recommend a check before either
  option and stay in free words.
- 2026-11-04 — the Resolution line belongs to the person answering, and co:op now reads a pending
  note on it as no answer, in every command. Swept the 108 decision.md files in this queue: 96 hold
  text on the line, and only one reads as a note (a done task's `Pending the user's answer.`), so no
  real answer changes meaning. The two blocked tasks that started this had been reset by hand.
- 2026-10-17 — both writers now ask for it: `coop tasks block --why` and the in-box `tasks_block`
  tool's `why` write `**Why it is blocked:**` after `**Blocks:**` and put the one-line question in
  the heading; the editable scaffold carries a placeholder for it, and both task READMEs show it.
- 2026-10-17 — created. Swept all 11 blocked decision.md files: 2 were already answered by the
  repo (main pushed, CI green) and closed with that evidence; 9 rewritten to this shape, 3 of them
  with changed options or recommendation (fork-record fence, release summary, case-insensitive
  secrets). The writers in `coop tasks block` do not ask why a task is blocked; queued as
  2026-10-17-ask-why-a-task-is-blocked-in-coop-tasks-block-an.
