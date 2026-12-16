---
name: desktop-package-build
description: verify the packaged desktop build when changing feature-gated GUI code
scope: architecture
sources: [gui/Cargo.toml, gui/package.sh, gui/src/main.rs, gui/src/acp.rs, Makefile]
check: make desktop
updated: 2026-12-16
---

# Check the packaged app when changing feature-gated GUI code

Match the feature guards on calls and their definitions. Run `make desktop` on
macOS before reporting a change to those paths as verified. It builds the app
with screenshots disabled and checks the bundle without replacing the installed
copy. Exercise the screenshot path separately with the default Cargo features.

## Changelog
- 2026-12-16 — The owner hit E0599 during installation after screenshot tests
  passed. Checked the GUI's screenshot guards and both build paths. The task
  and fork fixtures shared one unguarded call to `show_startup`, fixed here.
