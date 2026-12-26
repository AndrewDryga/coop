---
name: desktop-chat-actions
description: Keep completed one-time chat actions closed when the conversation is restored.
scope: architecture
sources: [gui/src/acp.rs, gui/src/ui.rs, gui/src/views/tasks.rs, gui/src/views/all_projects.rs, gui/src/views/loadout.rs, gui/src/selftest.rs]
check: make desktop-test
updated: 2026-12-25
---

# A completed chat button stays completed

Two File task suggestions became active again after restarting the desktop app.
Each press could have filed a duplicate task. Save the result with the conversation
and check it both when drawing the button and when handling the press. Scope it
to the message, position, kind and actual request. A later offer may be identical.

Block a second press while the first is pending. Leave canceled or failed actions
available to retry. Keep links, previews and review controls reusable. A restored
button can show what happened or open the result. It cannot grant approval or
escalate a stop request against a new run.

## Changelog

- 2026-12-25 — Checked task creation, follow-ups, decisions, handoffs, server
  requests, queue and fork controls. Checked repeatable links and approval
  panels separately. The native restart check covers an old filing, a confirmed
  filing and a failed attempt beside them.
