---
name: desktop-turn-progress
description: Save visible replies during a turn, time each active tool and bound Stop to the intended turn.
scope: architecture
sources: [gui/src/acp.rs, gui/src/acp/switch.rs, gui/src/ui.rs, gui/src/views/tasks.rs, gui/src/queue.rs]
check: make desktop-test
updated: 2026-12-25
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

## Changelog

- 2026-12-25 — Checked project, task and fork conversations, Stop and Send now.
  Covered a silent adapter, a full input pipe, a later turn, saved partial replies
  and overlapping steps with desktop tests.
