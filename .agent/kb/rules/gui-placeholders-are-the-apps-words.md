---
name: gui-placeholders-are-the-apps-words
description: a desktop field's placeholder is always the app's own fixed words, never text read from a file, an agent or a command
scope: architecture
sources: [gui/src/input.rs, gui/src/views/tasks.rs, gui/src/ui.rs, gui/src/onboard.rs, gui/src/views/checkout/comments.rs, gui/src/diagnostics/view.rs]
check: none
updated: 2026-12-18
---

# Write a field's placeholder in the app's own words

A placeholder tells the person what to type. In the desktop app (`gui/`) it is a fixed string the
app writes ("Type your answer, or choose an option above"), chosen from a short list when the
field's state changes. Never build it from text read from a task's files, an agent's reply or a
command's output. Such text can hold a template comment, markup or anything an agent wrote, and
in a placeholder it reads as the app's own words. Show that text above the field as plain text
instead.

**Why:** the owner, 2026-12-18, on a blocked task's answer field whose placeholder read "Your
answer to: <!-- Explain each choice and your recommendation. A human supplies the answers.": "this
placeholder is stupid". The words came from reading decision.md, and the read took the template's
comment line as the question.

**How to apply:** every `TextInput::new(…)` and `set_placeholder(…)` takes a string literal or a
constant; in a diff, a `format!` or a value from the model there is a violation. A file's own
text is read through the reader that drops coop's template comments (`readable`). No test checks
the placeholder; `a_decision_is_read_without_the_comment_coop_writes_above_it` checks only the
read. Review catches a new placeholder built from data.

## Changelog
- 2026-12-18 — written from the owner's note (task 2026-12-18-blocked-task-make-the-answer-the-main-control-of,
  commit b70f4efd1). Sweep:
  - Fixed: the answer field's placeholder in the task panel (`views/tasks.rs` `detail`), now one
    of three fixed strings; the "Decision, answered" section drew raw decision.md through
    `kept_prose`, now read without the comment.
  - Left: the Decision card already drew through `readable`, which drops comments; Needs you uses
    coop's parsed `question` field, never the file; the demo's decision texts hold no comment.
  - Swept every `TextInput::new(` and `set_placeholder(` in `gui/src`: all others take a literal
    or a constant (the New task fields, the review prompt, the switcher and filter menus, the
    new project form, Diagnostics search).
