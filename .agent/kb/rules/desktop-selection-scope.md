---
name: desktop-selection-scope
description: keep Git actions and commit drafts within the reviewed selection
scope: architecture
sources: [gui/src/git/checkout.rs, gui/src/git/checkout/hunks.rs, gui/src/git/checkout/undo.rs, gui/src/views/checkout.rs, gui/src/git/tests.rs, internal/cli/desktop_commit.go]
check: none
updated: 2026-12-16
---

# Keep actions within the reviewed selection

Bind a partial selection to the exact diff the user reviewed. Recheck the
file and index before writing, reject ambiguous overlaps and preserve other
staging. Give a one-item discard its own confirmation target so cancellation
keeps the original selection. Build an AI draft from the same candidate as
Commit and isolate the provider from the working directory. Drop stale replies.

## Changelog
- 2026-12-16 — The owner asked for block selection and selected-only drafts.
  Checked Review's whole-file and hunk actions, direct discard, undo and message
  generation. Exercised mixed staging and stale selection with the checkout
  tests. Menu targeting and composer state also need interaction review.
