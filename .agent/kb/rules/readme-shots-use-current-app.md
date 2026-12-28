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

Give Overview a mix of work a person can act on. Keep sample titles and
reasons short enough to read in the captured window. Change the sample data
when several copies of one request crowd out the other actions. Keep the
same ordering and grouping the live window uses.

Check before release and when refreshing the gallery. The check detects changed
inputs, replaced images and missing full-size links. Open each image to confirm
the intended view, controls and caption. Verify every before and after
thumbnail in Screens. A placeholder can pass a size and checksum check.
Give changed images new paths. Check both the embedded image and its
full-size link in an already open preview.

## Changelog

- 2026-12-28 — Zed still showed three approvals after the new Overview
  reached disk. Checked all eleven linked views and their full-size targets.
  Only the gallery uses these paths. The avatar keeps its public name.
- 2026-12-28 — The owner flagged repeated approval requests and clipped text.
  Checked the same requests in Needs you and Network and followed the search
  fork to its account. `make desktop-unit` checks that a fork review fits in
  the first five rows alongside approval, sign-in and task decisions.
- 2026-12-28 — Four of eight Screens thumbnails were still loading on a busy
  Mac. The native capture waits for them just as it waits for Compare.
- 2026-12-28 — Checked the task board, Screens, comparison viewer and branch
  drawer. The task panel now shows its own thread. Screens and Compare use the
  same completed task's pictures, including two tracked website previews.
- 2026-12-27 — Swept the tracked README files and desktop images. All seven tour
  PNGs matched December 9 captures. Only the root README linked them. The brand
  icon and the site's Zed screenshot are separate.
