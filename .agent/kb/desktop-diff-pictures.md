---
name: desktop-diff-pictures
description: how the desktop app draws changed pictures, SVG files and rendered Markdown in a diff, and the limits each byte passes first
subsystem: gui
sources: [gui/src/views/document.rs, gui/src/picture.rs, gui/src/svg_picture.rs, gui/src/views/checkout/feed.rs, gui/src/git/checkout.rs, gui/src/housekeeping.rs, gui/src/markdown.rs, gui/tests/svg_child.rs, gui/src/model.rs, gui/src/views/review.rs, gui/src/live.rs, internal/forkctl/review_objects.go, internal/forkspace/gitblobs.go]
updated: 2026-12-28
---

Review → Uncommitted changes draws a changed picture under its "Binary file" note
(`binary_picture`) and a changed SVG above its text diff (`svg_pictures`). Both end in
`picture_row`, which draws files only: every version that is not a file in the project is first
made into a file of the app's own under `~/.cache/coop-gui/diff/<hash>/`, which the daily sweep
empties after 30 days. The window and the viewer then draw it like any picture, and the viewer's
compare mode works on a pair unchanged.

Where each version comes from:

- New raster picture: the working file, through `Shell::agent_picture`, held to the checkout folder.
- Earlier version: `Snapshot::old_bytes` reads `<head>:./<path>` with `git cat-file blob` through
  the trusted reader, capped at `picture::MAX_FILE`. `picture::keep` measures it (kind, pixels,
  frames) before it is written. The file is named `before-<name>` or `after-<name>`, which the
  viewer reads as the sides of a pair.
- SVG, both versions: `checkout::working_bytes` (only while the file is still the one the review
  read) or `old_bytes`, then `svg_picture::render_apart`, then `picture::keep` on the PNG.

Kept pictures are looked up by `Review::kept_key`: the base commit for the earlier version, the
working file's fingerprint for the new one, plus the path. A row asks for a missing version
through `Feed::kept_wanted`; `load_kept` reads it off the window's thread, two at a time.

A changed Markdown file has a **Rendered** toggle in its heading (`can_render`). On, the file's
slot is one row (`Slot::rendered`, height 1) that holds the page drawn by `document::page` from
the working file (`load_page`, `checkout::working_bytes`, at most 512 KiB). The flag follows the
path across refreshes. A comment or a hunk jump on the file switches it back to the diff
(`Feed::unrender`), because both point at diff lines. A comment being written on a rendered or
folded file shows above the list, as it already did for a folded one.

The page resolves relative links from the file’s folder. Only a page with a checkout root can
follow a parent component, and the destination must resolve inside that root. A picture cache
entry includes the root that allowed it. The decoder checks the opened file again.

Traps:

- An SVG is untrusted. Never hand one to `gpui::img` or `gpui::svg` by path: GPUI parses with
  usvg's default options, which open any local path an `<image href>` names and unpack a
  compressed file of any size. `svg_picture::render` refuses both and takes an embedded picture
  only through `picture::measure`.
- The SVG child runs with a five-second deadline. On macOS it denies access by default,
  permits system fonts, and uses the space-efficient allocator. After loading fonts it limits
  additional address space to 192 MiB before reading the SVG. The shared cache already occupies
  hundreds of GiB of virtual space on some Macs. The parent bounds the reply by the PNG encoder’s
  maximum and eight dimension bytes. `cargo test --test svg_child` runs the actual app on text
  and deeply nested layers. A separate subprocess test checks denied file, socket and memory calls.
- `screenshot_tile` puts a mark under the picture, which shows through a transparent picture.
  Diff pictures use `picture_tile` without the mark.
- Screenshot steps in `COOP_GUI_TASKS` run before the changed files load. To press something in
  the diff for a shot, use real clicks with a first click that only spends time:
  `COOP_GUI_CLICK_WAIT=1500 COOP_GUI_TASKS="checkout=<project>,click=<x>x<y>,click=<x>x<y>"`.
- Screenshot mode waits for these pictures through `Shell::checkout_pictures_late`; a new async
  picture source must be counted there or the shot is taken before it loads.

## Committed pictures

Opening a commit from a branch uses the commit view. That view, a fork’s Files tab and the
individual commits on its Commits tab share `with_pictures`. Git’s `--full-index` names the two
objects on a binary note. `Diff::blobs` holds those IDs by row and the file’s Viewed mark includes
them. A zero ID means the file was added or deleted. The visible row asks for both sides together
and reuses `keep_version`, `picture_row` and the comparison viewer. A fresh review retries reads.

`review_bytes` runs the project’s trusted reader for a project commit. For a fork it asks
`coop fork review <name> --blob <full-id>` from the **project** directory. The fork view asks the
CLI for individual commit patches too. Ordinary reviews keep the fetched tip in the project.
Isolated reviews validate the generation and open that fork through the observation boundary.
A blob must occur in a change in the range, including intermediate commits. Missing, oversized
and unavailable objects get no tile. Never substitute a file from the working tree.

## Changelog

- 2026-12-28: added committed binary pairs and the fork review object boundary.
- 2026-12-28: documented the renderer limits and the separate link base and picture root.

- 2026-12-27: created with the picture, earlier version, ICO and BMP, SVG and rendered Markdown work.
- 2026-12-27: after review: a kept picture's folder is named by the whole SHA-256, each write uses its own part file, a rendered file answers no diff row, page places are 1024 apart, an SVG Git calls binary draws once.
