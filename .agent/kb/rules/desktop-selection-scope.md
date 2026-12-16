---
name: desktop-selection-scope
description: keep Git actions and commit drafts within the reviewed selection
scope: architecture
sources: [gui/src/views/checkout/composer.rs, gui/src/views/checkout/feed.rs, gui/src/ui.rs, gui/src/git/checkout.rs, gui/src/git/checkout/hunks.rs, gui/src/git/checkout/undo.rs, gui/src/views/checkout.rs, gui/src/git/tests.rs, internal/cli/desktop_commit.go]
check: none
updated: 2026-12-16
---

# Keep actions within the reviewed selection

Bind a partial selection to the exact diff the user reviewed. Recheck the
file and index before writing, reject ambiguous overlaps and preserve other
staging. Discard one hunk directly and keep Undo in the header. Confirm
whole files and multiple hunks in a compact row. Keep the discard target
separate from the composer's selection. Build an AI draft from the same candidate as
Commit and isolate the provider from the working directory. Drop stale replies.

Keep the commit provider and model independent of chat, task and review
preferences. Changing file focus must preserve selected blocks in other files.
Keep a visible route to the complete diff from any single file.

## Changelog
- 2026-12-16 — Checked the hunk toolbar, composer and file menu. The owner
  found repeated hunk confirmations disruptive. Only a single hunk skips
  confirmation. Tested consecutive discards and newest-first recovery.
- 2026-12-16 — The owner requested separate draft settings and scrolling across
  files. Checked task, review, Super Agent and automatic review picker storage.
  The shared picker writes run defaults. Commit messages now save a separate
  key and reuse the shared menu and Review file header controls.
- 2026-12-16 — The owner asked for block selection and selected-only drafts.
  Checked Review's whole-file and hunk actions, direct discard, undo and message
  generation. Exercised mixed staging and stale selection with the checkout
  tests. Menu targeting and composer state also need interaction review.
