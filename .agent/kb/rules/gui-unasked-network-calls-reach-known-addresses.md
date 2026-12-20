---
name: gui-unasked-network-calls-reach-known-addresses
description: a network call the desktop app starts on its own goes only to an address a press of the person's has reached before
scope: security
sources: [gui/src/live.rs, gui/src/views/review.rs, gui/src/git.rs]
check: make desktop-test
updated: 2026-12-19
---

# The app contacts on its own only addresses a press has reached

A fetch, or any other network call the desktop app (`gui/`) starts without a press, goes only to
the remote addresses that a fetch or an update the person pressed has reached in that checkout
(`live::fetch_unasked`, `fetched-remotes.json` in the app's state folder). When the checkout's
remote addresses change, the app waits for the next press. Such a call also has a limit on its
whole run time and on how much output it keeps, and takes turns with a pressed command in the
same repository.

**Why:** a box can write the repository's Git config. The app's Git view lets `remote.<name>.url`
and `url.<base>.insteadOf` through, so an automatic fetch would send a request from the host to
an address an agent chose, outside the box's network filter. Found by the review of the automatic
fetch the owner asked for on 2026-12-19 ("should the app fetch on its own": "yes").

**How to apply:** start no network call from a timer or from opening a page without this check.
A new automatic call records nothing as reached: only a pressed command does
(`remember_remotes` after a successful `remote_git_within`).

## Changelog
- 2026-12-19 — written with the fix. Swept `gui/src` for calls from `render` or a timer that reach
  the network: the automatic fetch (`watch_remotes`) is the only one that contacts an address from
  the repository. The usage lookup and the update check contact fixed provider and release hosts.
