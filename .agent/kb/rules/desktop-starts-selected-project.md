---
name: desktop-starts-selected-project
description: start the selected dev server and show each project's own published ports
scope: architecture
sources: [internal/cli/status.go, internal/cli/up_serve.go, internal/cli/desktop_services.go, internal/box/desktop_services.go, gui/src/views/boxes.rs, gui/src/live.rs, gui/src/ui.rs]
check: none
updated: 2026-12-15
---

# Start the selected project's app

When a project declares `serve.command`, its desktop start action runs `coop up --serve`.
Keep that action available when only a dependency is running. Give the app and each
dependency separate rows. Show named ports on the server that owns them, including
ports published through its network controller.

Use the owning project name on each server row. In the sidebar the project already
has a heading, so use the run label there. The terminal shortcut follows the main
container for that run, even when a helper or private service shares its execution ID.

On desktop quit, stop only the dev servers and Compose instances that launch
started. Check for other live consumers before stopping them. Never infer ownership
from a visible row or run a project-wide teardown on quit.

## Changelog
- 2026-12-15 — the owner saw a detached backend survive its web app. Checked plain
  starts, foreground servers, nested automatic dependencies and reused services.
- 2026-12-15 — checked Boxes, the sidebar and the bottom terminal after the owner saw
  two runs called box. Both entry points now open the same main container log.
- 2026-12-15 — owner saw only the backend after starting the web app. Swept desktop
  startup paths and fixed the live Boxes action. The service simulator, screenshot
  fixture and structured review probe explicitly exercise plain `coop up`.
