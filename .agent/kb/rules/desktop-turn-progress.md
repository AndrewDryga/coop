---
name: desktop-turn-progress
description: Save visible replies during a turn, time each active tool and bound Stop to the intended turn.
scope: architecture
sources: [gui/src/acp.rs, gui/src/acp/activity.rs, gui/src/scroll.rs, gui/src/acp/switch.rs, gui/src/ui.rs, gui/src/views/tasks.rs, gui/src/queue.rs, internal/cli/acp_box_wait.go, internal/cli/desktop_budget.go]
check: make desktop-test
updated: 2026-12-27
---

# Keep a conversation usable through interruption

A person saw a search time climb for minutes, pressed Stop and lost the visible
reply on relaunch. Keep the dispatch receipt until there is evidence of delivery.
Save streamed text and steps while they are visible. Flush pending work on quit.
Reopen partial answers as interrupted and keep uncertain messages out of automatic
delivery. Never infer successful completion from the last row of a transcript.

Time each active call from its own start. A completed call belongs in the steps.
A request to stop can reach a pipe whose reader never replies. Keep the window
responsive, allow normal cancellation, and apply any timeout only to the same
process and prompt. A later turn must survive an earlier deadline.

Use reported activity in the conversation and the running box. Keep agent
work and messages visible when steps are folded. End a child only on evidence
about that child. An agent launch or wait can finish while work continues.
Keep the last line visible when queued messages resize the composer if the
person was at the end. Preserve a reader's position further up.

Place the steps above their team summary. Preserve explicit failures and stops.
Only a provider event that guarantees child work has drained can settle
a background launch without a child result. Say “Finished” in that case.
Reopening a conversation without that evidence must show the uncertainty.
Keep consecutive agent messages separate when the adapter identifies them.

Keep startup stage, elapsed times and the log link on one line. Show
the stage duration bare and label only the total, as in `7s · 9s total`.
Shorten the stage label first and make its full text available on hover.

A restored project's first live read and approved build go ahead of idle
work. Give a later selection the same priority. Leave a running build alone.
An open editor session can still be holding the prompt. Show the current
build slot, setup step, failure or approval and its log until the box serves.
Keep separate warnings when folding repeated progress lines.

## Changelog
- 2026-12-27 — Removed “here” from the shared startup timer. Checked the task,
  fork, project and box wait paths. They all use the same formatter.
- 2026-12-27 — Checked selected and idle builds, Super Agent, task and fork chats,
  the work list and combined startup notices. A holding session used to show
  an agent response wait before the message could reach the agent.

- 2026-12-27 — Checked the shared startup row for task, review and project
  chats. The narrow task drawer used a second line for timing.

- 2026-12-27 — Checked Claude background launches, interrupted sessions,
  message routes and Codex child updates in the shared transcript renderer.

- 2026-12-27 — Checked Super Agent, task and Review conversations, saved
  partial turns, overlapping children and the running box description.

- 2026-12-25 — Checked project, task and fork conversations, Stop and Send now.
  Covered a silent adapter, a full input pipe, a later turn, saved partial replies
  and overlapping steps with desktop tests.
