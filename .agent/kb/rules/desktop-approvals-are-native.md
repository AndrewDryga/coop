---
name: desktop-approvals-are-native
description: the desktop app answers every approval in its own panel from coop's JSON review and digest, never by running coop in its console for a person to type y
scope: architecture
sources: [internal/cli/net_settings.go, gui/src/approve/settings.rs, gui/src/approve.rs, gui/src/approve/lfs.rs, internal/cli/lfs_cmd.go, gui/src/start.rs, gui/src/views/network.rs, gui/src/ui.rs, internal/cli/net_approve_json.go, internal/cli/net_approve.go, internal/cli/up_review_json.go, internal/cli/services_cmd.go, internal/cli/up_serve.go, internal/cli/uses_start.go, gui/src/ui/box_review.rs, internal/box/build_review.go, internal/cli/build_review.go, internal/networkstate/project_builds.go]
check: make desktop-test
updated: 2026-12-29
---

# Answer approvals in the desktop app's own panel, not in a terminal

Every approval the desktop app (`gui/`) offers is drawn by the app and answered with its own
buttons. coop gives the app what a terminal would ask as values (`coop approve --json`: the review,
and a digest of everything a yes saves), and the app's yes runs the command that saves exactly that
review (`coop approve --digest <digest> --yes`). Never open the console so the person types `y` at
coop's `[y/N]`.

When an approval has no program form yet, add one to coop in the same shape (a JSON review whose
digest covers what a yes saves, and a `--digest … --yes` save that refuses a changed review), then
draw it in the panel. The console stays only for a review coop names in `needs_terminal`
that JSON cannot carry, such as a path that is not valid UTF-8.

For a build, keep the one-use answer on the private pipe of the process holding
the saved files. Reuse the file review controls, show the open-network consequence
once and keep build consent separate from all other approvals.

**Why:** the owner, 2026-12-14, with a screenshot of the app's console waiting on coop approve's
"Add these rules and approve them for new runs and running editor sessions? [y/N]": "all approvals
should have our own custom ui not terminal". It follows their 2026-12-10 rule for the app: "what is
the point of showing command if everything should be done in UI (except some extreme edge cases)".

**How to apply:** a new approval in coop gets its `--json` field and its digest coverage in the same
change, and the app's panel (`approve.rs` parts and question, `views/network.rs` foot) shows it. A
button labelled Review, Approve or Add rules opens the panel (`open_approval`), never `console`.
Keep coop's words for the question, and show only what a yes saves plus what the person must do
by hand. A save that leaves another review waiting shows that review next in the same panel. Check
in the self-test (`--selftest`) that the button opens the panel and a yes settles the request.

An approval panel shows no console text, not even after a start fails: the console also carries
what the project's own programs print, such as a dev server, and a line there must never read as
coop's words beside an Approve button. Say what happened in the app's words and point to the console.

Ask once when the preview covers the whole permission change. Show the old
and new values together once per changed field and list every rule that will
be removed. Say the reach of each network mode in its control's hover text.
Keep the preview header and last changes visible during a new read. Disable
Save until the new digest arrives. Offer **Save and approve** only with an
exact approval digest from that preview. Recheck both the settings and the
permission after saving. Show a fresh review for anything else. A file-only
save never grants permission.

Keep routine next-run policy explanations in the Network settings tooltip.
The live session diagram only needs actionable warnings and data availability.
Leave empty history quiet. Show progress in the selected session while waiting
for its first snapshot. Report a failed read only after the reader fails.

## Changelog
- 2026-12-23 — Files a box proposes to change on the host (`host_files` in `coop approve --json`)
  are a section of the panel with their own Apply and Decline, answered with
  `--host-files-digest`; the access review's yes never carries that digest (unit tests in
  `gui/src/approve.rs`, a self-test step, and their own Needs you row).
- 2026-12-19 — The owner moved the line under Filtered, Open and Offline into each control's hover
  text ("drop this text for all 3 options and move it into hover help text"); the rule no longer
  asks for a visible line beside the control.
- 2026-12-18 — Rechecked the SSH host with no saved key: coop asks it through `read_host_keys` and
  `--host-keys`, so the panel asks "Trust these host keys?"; `needs_terminal` comes only from
  `notUTF8` (internal/cli/net_approve_json.go). The demo's terminal stage now uses that reason, the
  panel shows it in a warning with the settings disabled, and the refused foot no longer copies
  `coop approve`.
- 2026-12-18 — `coop up --serve [--watch]` gained the program form: `--json` reviews the dev server
  (`serve`: command, watch, egress, whether coop up starts the services) with the services'
  questions, and `--digest <digest> --yes [--allow-secret-files] [--restart-uses]` starts it asking
  nothing. A `uses:` restart is now in every review (`restart_uses`), and a reviewed start, plain or
  `--serve`, restarts only with `--restart-uses`: a released app's yes never showed the field, so
  without the flag it restarts nothing, asks nothing and prints the command. Swept `internal/cli` for questions a reviewed start could still reach: none left
  (`offerRestart`, `askServiceVolumes`, `askServiceSecrets` all take the reviewed answers). The app's
  Start dev server still runs the interactive form until its own task switches it.
- 2026-12-18 — Start services had gone back to an interactive `coop up` in the console. It now asks
  in its panel beside Boxes and hands the console `coop up --digest <digest> --yes`, which shows the
  output and asks nothing. Swept `gui/src`: one remains, Start dev server's `coop up --serve`,
  which takes no `--digest` (its services and `uses:` restarts can still ask at the terminal).
- 2026-12-18 — Start dev server now asks in the same panel: `coop up --serve --json`, its command,
  watch, network mode and services shown, then `coop up --serve --digest <digest> --yes`. Both starts
  ask about `restart_uses` by name and add `--restart-uses` only on that yes; a refusal reopens the
  panel with coop's reason and Review again. Swept `gui/src`: no `coop up` runs interactively except
  for a `needs_terminal` review.
- 2026-12-18 — The refused start's panel had shown the console's lines after coop's heading, and a
  dev server shares that console: it could print the heading and its own words into the panel. The
  panel now says "Not started" in the app's words and keeps Review again; added the no-console-text
  line above.
- 2026-12-16 — The owner flagged two identical reviews for Open. Checked
  project and fork mode edits, service rules and SSH follow-ups. Rule
  additions already have an explicit combined action. SSH still needs its
  separate key review.
- 2026-12-16 — Checked the map, connections, record drawer and settings
  after the owner reported a false failure and a flickering preview. The
  drawer already distinguished a pending read from a failed one.
- 2026-12-16 — The owner asked for a simpler Network settings panel. Checked
  project and fork settings, service rules and permission reviews. Only the
  file preview repeated each field in a pair of colored rows.
- 2026-12-16 — The owner flagged the CLI policy sentence atop the session
  map. Checked Network, approval panels and the CLI summary. Only the map
  repeated this explanation beside live traffic.
- 2026-12-16 — Checked Network, Needs you and fork review entry points. They share the native panel.
- 2026-12-14 — written with the service rules offer: `coop approve --json` carries `service_rules`
  with a digest, `--digest … --yes` adds and approves them, and the app's Add rules opens the panel
  (2026-12-14-add-a-project-s-missing-service-rules-from-the-d). Swept `gui/src` for console and
  terminal runs of coop that ask: four remain, each queued. A fork's access review runs in the
  console (2026-12-14-review-a-fork-s-access-request-in-the-desktop-ap). Start services runs
  `coop up` there for its Docker-volume, secret-file and `uses:` restart questions
  (2026-12-14-approve-coop-up-s-docker-volumes-and-secret-file). `box.ssh` host keys and client key
  go there through `needs_terminal` (2026-12-14-trust-box-ssh-host-keys-and-the-ssh-client-key-i).
  `mcp:` and `uses:` reviews have no JSON at all
  (2026-12-14-approve-a-project-s-mcp-servers-and-uses-depende). Sign-in, `git push`, builds and
  log views also use the console. They ask for no approval and are out of scope. Gated by
  `make desktop-test`: its self-test opens each approval from its button and settles it in the
  panel, so a button sent back to the console fails.
- 2026-12-14 — `mcp:` and `uses:` reviews joined `coop approve --json` and the panel
  (2026-12-14-approve-a-project-s-mcp-servers-and-uses-depende). A fork's access review opens in
  the panel for the fork's folder (2026-12-14-review-a-fork-s-access-request-in-the-desktop-ap).
  Two remain: `coop up`'s questions and `box.ssh` keys.
- 2026-12-14 — `box.ssh` host keys and the agent's one key are asked in the panel after the yes:
  `coop approve --digest <digest> --host-keys` reads the keys, and `--yes` saves the answers by
  their own digest (2026-12-14-trust-box-ssh-host-keys-and-the-ssh-client-key-i). `needs_terminal`
  is left only for a path that is not valid UTF-8. One remains: `coop up`'s questions.
- 2026-12-14 — `coop up`'s questions joined: `coop up --json` prints the volume and secret-file
  review with a digest, `--digest … --yes` starts only that review, and Start services asks in a
  panel beside the Boxes page (2026-12-14-approve-coop-up-s-docker-volumes-and-secret-file). Swept
  `gui/src` again: every approval is answered in the app; the console stays only for a review coop
  names in `needs_terminal`.
- 2026-12-25 — Checked chat, Needs you, task instructions, setup, diagnostics
  and background builds. Changed project inputs open the same native diff.
  Setup retains its combined review. An already approved rebuild stays automatic.
- 2026-12-28 — Tracked files hidden by name are shown or hidden in their own panel under Loadout → Secrets, each row by its
  own path and digest (`coop approve --share-file <path> --digest <digest> --yes`).
- 2026-12-29 — `coop lfs release` had only the terminal form. `coop lfs --json` now prints a digest of the project, hash
  and files, and the hidden files panel releases one entry with `--digest <digest> --yes`. It refuses in a box.
