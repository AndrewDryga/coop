---
name: gui-clipped-labels
description: show the full text on hover when a desktop label is shortened
scope: architecture
sources: [gui/src/model.rs, gui/src/views/checkout/composer.rs, gui/src/controls.rs, gui/src/ui.rs, gui/src/views/review.rs, gui/src/views/tasks.rs, gui/src/views/boxes.rs, gui/src/views/loadout.rs, gui/src/views/presets.rs, gui/src/views/skills.rs, gui/src/pieces.rs]
check: none
updated: 2026-12-27
---

# Reveal shortened labels on hover

Give the primary label room before expanding charts or gaps. In a table,
check nested rows at the minimum width and across layout breakpoints.
Let secondary identifiers wrap into spare space before clipping the name.

When a desktop label loses text, hovering that label must show its full value.
Use the shared `ClippedLabel` methods for ellipses, paths and line limits. Pass
both the display value and the full value for deliberate abbreviations such as
short commit IDs. Keep redactions in both values.

Let labels that fit keep their usual hover behavior. Keep row actions clickable
and give repeated rows distinct IDs. A tooltip that already includes the full
value and an action hint can serve both purposes.

In a model selector show the configured model name with a muted `*` and
explain it on hover. Use **Auto** when the provider chooses the model.
Keep the marker separate from the name so clipping and search still work.
In the commit toolbar, keep the wand and provider dropdown icon-only.
Show the provider and model on hover and the full choices in the menu.

In Loadout, explain which projects get an item and where its access can
change. Identify the period and grouping of usage counts. In the agent
picker, show what a helper is for using its configured reasons.

## Changelog
- 2026-12-27 — Checked the five Loadout categories and the preset picker.
  Server counts follow the server name. SSH counts follow the host across
  users. A repository skill can be shared as a copy. Long sentences must
  wrap inside the card, including lines drawn in a single color.
- 2026-12-16 — Checked the commit, chat and task composers. Only the commit
  toolbar pairs a draft action with a provider dropdown. Keep both in place
  as the selection changes and while the draft is being generated.
- 2026-12-16 — The owner asked for a light asterisk. Checked run, task,
  Super Agent, fork review, automatic review and commit message selectors.
  Both picker implementations share the same menu row.

- 2026-12-16 — Expanded Boxes rows lost their names as the window grew.
  Checked the other desktop views for the same fixed-column switch. Only
  Boxes enlarged all its resource columns at once.
- 2026-12-15 — The project name in Shipped was unreadable when clipped. Swept
  the desktop for truncation and line limits and moved them into shared controls.
