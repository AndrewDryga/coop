---
name: gui-reuse-existing-surfaces
description: reuse existing desktop controls and give detailed investigations a navigable page
scope: architecture
sources: [gui/src/views/accounts.rs, gui/src/views/network.rs, gui/src/views/activity.rs, gui/src/views/review.rs]
check: none
updated: 2026-12-12
---

# Keep each desktop detail in one place

Before adding a panel, look at the whole window and the next screenful. Leave
a summary alone when its details already appear on the page. When something
must stay visible during scrolling, pin the original row with its controls.
Check the transition into the next row and click through every pinned control.

Give investigations that need search, sorting and history their own page.
Start with the selection the reader clicked. Keep a clear route back.

## Changelog
- 2026-12-12 — owner feedback on duplicate account limits, the inline network
  breakdown and the second file path in Review. Checked the account cards,
  map and record counts, fork and commit diffs, and Overview. Overview's
  links take the reader to the page that owns the details.
