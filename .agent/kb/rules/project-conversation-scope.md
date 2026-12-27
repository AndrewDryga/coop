---
name: project-conversation-scope
description: keep a project conversation and its actions inside that project
scope: architecture
sources: [gui/src/brief.rs, gui/src/ui.rs, gui/src/acp.rs, gui/src/views/tasks.rs, gui/src/views/all_projects.rs, gui/src/ui/automatic.rs]
check: cd gui && cargo test --locked local_conversations_never_delegate_actions_to_another_project
updated: 2026-12-27
---

# Keep each project conversation local

A project's Super Agent receives only that project's brief and acts only there.
Check the owner when resolving a suggestion and again on click. Saved replies,
automatic groups, screenshots and box prefixes follow the same boundary.
Only All Projects may coordinate included projects. Exclusions also apply to
restored conversations and pending overview writes.

## Changelog
- 2026-12-27 — A project agent recommended forks in another project. Checked
  the brief, prompt, saved sessions, action lookup and dispatch, automatic
  groups, handoffs and links. Added a regression for mixed project targets.
