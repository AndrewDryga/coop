---
name: readme-shots-use-current-app
description: capture the README gallery with the current Mac build and check for drift before release
scope: docs
sources: [README.md, .github/assets, Makefile, gui/readme-shots.sh, gui/README.md, gui/RELEASING.md, gui/src, site/assets/img/og-image.png, site/assets/img/og-orchestrator.png]
check: make readme-shots-check
updated: 2026-12-28
---

# Capture the README gallery from the current Mac app

The owner found that the README showed a desktop many changes behind the app.
Use `make readme-shots` on a Retina Mac. Keep the sample data labeled and the
native frames intact. A cached image in `gui/shots/` can be old or contain a
person's projects.

Show an open task with its own agent conversation. For completed work, show
the Screens list and a comparison with visible differences. Use public images
and fresh captures for the examples inside the viewer.

Check before release and when refreshing the gallery. The check detects changed
inputs, replaced images and missing full-size links. Open each image to confirm
the intended view, controls and caption.

## Changelog

- 2026-12-28 — Checked the task board, Screens, comparison viewer and branch
  drawer. The task panel now shows its own thread. Screens and Compare use the
  same completed task's pictures, including two tracked website previews.
- 2026-12-27 — Swept the tracked README files and desktop images. All seven tour
  PNGs matched December 9 captures. Only the root README linked them. The brand
  icon and the site's Zed screenshot are separate.
