---
name: help-output-style
description: "UPPERCASE help headings, aligned command rows, practical prose and numbered how-tos"
scope: cli-output
sources: [internal/cli/help.go, internal/cli/cli.go, internal/cli/fork_cmd.go, internal/cli/presetcmd.go, internal/cli/help_test.go, internal/cli/conformance_test.go, tools/gendocs/main.go]
check: "none"
updated: 2026-12-05
---

# Help output: consistent headings, useful commands, practical guidance

- Formal help reference sections use UPPERCASE headings, including OPTIONS and command groups.
  `Usage:` is a label. This does not turn runtime next-action prose into uppercase headings:
  a sentence explaining which file to edit should remain a sentence, not "EDIT ITS AGENTS".
- One command per row, with a short action-oriented description. Do not hide several commands
  behind a verb placeholder or join their explanations with middle dots.
- RUN AGENTS gives each registered agent its own start row (`coop antigravity`, `coop claude`, …),
  never a generic agent placeholder or one row joining the names. Derive the rows from the provider
  registry in every menu state. GET STARTED may say `coop <agent>` beside `coop login <agent>`.
- Pad columns on plain text before applying color; use a minimum two-space gap even for a long
  syntax example. Top-level command cells stay at most 32 runes; full focused syntax must not
  omit required arguments to satisfy that index limit. See [[no-color-in-width-fields]].
- Group by the user's job. A heading may include one short explanation or concrete file path.
  Options and detailed examples belong on the focused page, not in the top-level menu.
- Keep a command's secondary machine-output flags in focused help when the short menu describes
  its human action; `tasks watch --json` is one snapshot, not a live JSON watch.
- A shipped command family must be discoverable from the main menu and user guides, not just
  callable by someone who already knows its name. Connect the whole workflow: preview/run,
  inspect outcomes, diagnose exceptions, and take the next action. Each leaf gets focused help
  and relevant completion; an error count without a route to its cause is not useful output.
- Explain the thing briefly, then show how to use it. Lists of concepts are actual bullets;
  sequential how-tos use numbered steps with properly nested commands/config. Do not format a
  how-to as if it were a subcommand table.
- Show only accepted arguments in selectable choices. Name the concrete file a command acts
  on: for example, services in `.agent/compose.yml`, not unexplained "sibling services".
- Use a labeled next-help pointer. An orphan `coop help net` is not guidance; say
  `For more details see:`, then indent the command. Avoid repeating content owned by a linked
  topic or appending an unrelated all-commands footer to a self-contained guide.
- Keep indexes plain and scannable. Runtime output examples embedded in help retain their
  actual status formatting; do not rewrite an example merely because runtime stats use `·`.
- Every page has one shape: the title, `Usage:`, an optional intro indented two spaces, OPTIONS,
  EXAMPLES (plural even over one example), the deeper sections, EXIT STATUS, then the closing
  pointers (`Start again: coop up`, `For more details see:`) at column zero after a blank line.
  A heading's content starts on the next line, indented. Nothing else starts at column zero:
  indentation shows what a line belongs to.
- Every line fits 80 columns. Every two-column table aligns its second column, a wrapped
  description continues in that column, and stacked pointers align their commands. Rewrap a
  paragraph rather than leaving a one-word tail.
- A page fits on one screen: what the command does, how to run it and its main options. Caveats
  move to the docs page its closing `Guide:` line links, never deleted; a security fact keeps a
  one-line summary on the page. Upgrade notes belong in MIGRATING.md, not in help or in a
  generated template.
- A flag several commands share reads the same everywhere: the network flags and `--peer` render
  from one definition in help.go (`networkOptionRows`, `peerOptionRow`), never re-worded per page.
  `-f` stays `--follow` on `coop fork logs`, as in `docker logs -f`, though it is `--force` on
  `fork rm` and `fork merge`; each page names its own meaning.

**Why:** consistent structure lets new users scan without learning a different style for each
page. Help needs to explain what to do, not expose the implementation. Complete examples prevent
future agents from inventing flags or rewriting approved copy.

**How to apply:** update shared renderers, focused pages, completion and generated references
together. Table-driven tests should cover headings, row gaps, and full command-path routing;
the full manual must be assembled from the same pages, not a second command registry.
`make docs-check` pins every page's bytes through the generated `docs/cli.md`: review a page's
wording in that diff, and do not copy the page into a fixture under `testdata/approved`. A page
never ends in a newline (TestManualPagesEndWithoutANewline): `coop help` adds the one it prints.
TestHelpPagesFitTheTerminal, TestHelpColumnsAlign, TestHelpPagesShareOneLayout and
TestSharedOptionRowsReadTheSameEverywhere read every manual page and the reference menu for the
width, table, page-shape and shared-flag bullets above;
TestHelpRowsAlign, TestHelpTextAligned, TestAllHelpAvoidsMiddleDots and TestCLIConformance
cover older parts. The editorial bullets (practical prose, grouping by job, discoverability)
still ride on review, so `check: none` stays.

## Changelog
- 2026-12-05 — owner decision: with `antigravity` the joined row `coop <antigravity|claude|codex|grok>`
  is 36 runes, over the 32-rune cell, so RUN AGENTS now lists one row per agent (TestHelpRunAgentsNamesProviders).
- 2026-12-05 — the registry's names are now antigravity, claude, codex and grok (checked against the
  regenerated site/llms.txt).
- 2026-11-17 — the dossier's one renderer is `forkBriefAt`; the `forkBrief` wrapper is gone (audit FC-19).
- 2026-11-17 — removed `selfContainedHelp`, `selfContained` and `printCommandHelp`: every page ends itself, so `printHelpPage` is the one printer and the all-commands footer is gone from the code (audit find C2-18).
- 2026-11-03 — the network flags read three ways ("load network rules", `--allow-domain <name>`,
  "add this file's network rules for the run") and `--peer` four. Added the shared-flag bullet:
  run, shell, the four agent pages, acp, fork, fork acp and loop now embed the same rows, and
  TestSharedOptionRowsReadTheSameEverywhere fails on any page that re-words them. Kept `-f` as
  `--follow` on fork logs (the lead's call, matching Docker).
- 2026-11-03 — the owner called usage, up, build, eval run and sessions quiescence walls of
  caveats a user cannot act on, and the up page and the project.yaml template carried upgrade
  notes. Added the one-screen bullet. Cut those five pages to 21–40 lines; each fact moved to
  usage-reports, box, evals or session-api docs (missing ones added there), the upgrade notes to
  MIGRATING.md. Swept the other pages for upgrade notes: none left.
- 2026-11-03 — a manual test of every page found a broken WORK column on the tasks page, a
  misaligned sessions row, EXAMPLES before OPTIONS on nine pages, EXAMPLE beside EXAMPLES, init's
  bullets and net's how-to at column zero, closing pointers indented into the last section, and
  lines up to 92 columns. Added the page-shape and width bullets and three tests that read every
  manual page (they replace TestHelpOptionRowsAlign, which checked OPTIONS blocks only). Swept
  the menu and 85 pages: fixed every hit, moved column-zero prose under its section or into an
  intro, and shortened the menu's three rows past 80 columns (its four approved transcripts
  follow).
- 2026-10-15 — deleted the 73 help-page fixtures in `internal/cli/testdata/approved` (maintenance
  audit decision 3.6d). Each was a byte-exact copy of one `docs/cli.md` section, compared with
  the same help.go string the manual renders, and `make docs-check` already fails when that
  string changes without regenerating the docs. Swept every `*help*` fixture against the
  sections: 73 copies, 6 kept (the four menu states and two help-topic errors, which the manual
  never prints). The fixture paths in the 2026-10-04 and 2026-09-11 entries are history. check
  stays none: docs-check pins bytes, not this card's style. The deleted net test was the only
  guard against a trailing newline, which the manual trimmed and docs-check could not see: the
  seven eval pages had one, so `coop help eval` printed a stray blank line. Dropped it, removed
  the manual's trim, and TestManualPagesEndWithoutANewline now pins it.
- 2026-10-04 — option descriptions on the ACP page started one column late on two rows, and the
  approved fixture pinned the drift. Swept every help source with the new TestHelpOptionRowsAlign:
  in each blank-line group of an OPTIONS block, every description and continuation line starts in
  one column, at least two spaces past the option. It found the same drift on the run, shell and
  init pages, and a one-space gap in the fork page's NETWORK OPTIONS; all five are fixed with their
  fixtures (13, 14, 15, 59, 67). check stays none: the test covers alignment, not the whole card.
- 2026-09-27 — kept the `tasks watch` row focused on its live human action after the user
  questioned `--json` in that row. Swept the main menu for `--json` rows: this was the only one;
  focused watch help still explains the single-snapshot flag.
- 2026-09-22 — user could not find evals in root help or docs, and could not diagnose three
  errors from a comparison. Swept root/focused help, completion, README, website guide and
  generated references: eval was missing from the menu/guides and had no result inspection.
  Repaired together with store-backed run discovery. TestEvalDiscoveryAndFocusedHelp and
  TestEvalCompletionFollowsTheWorkflow guard this journey; the broader editorial rule still
  needs review, so check remains none.
- 2026-09-13 — restored the user-approved concrete provider row (audit F14). Swept
  renderMenu's first-run, signed-in, service and reference variants plus generated
  CLI/man/llms references: RUN AGENTS had one generic-row regression; GET STARTED
  was already registry-driven. TestHelpRunAgentsNamesProviders now covers all five
  variants; this partial guard does not enforce every rule in the card.
- 2026-09-11 — the runtime/integration family's pages are byte-pinned against the approved manual
  (`internal/cli/testdata/approved/{14,15,67,69,73,74,75,76,77}-*.txt`, TestApprovedRuntimeHelpPages):
  run, shell, ACP, the sessions family and each of its five leaves, sign, completion, prompt and
  version. Leaf pages register in the SAME `commandHelp` map under their full path
  ("sessions serve"), so `coop help <family> <leaf>`, `coop <family> <leaf> --help` and the manual
  read one source; `helpForPath` resolves the leaf before falling back to the family. All of these
  pages end themselves, so they joined `selfContainedHelp` and dropped the all-commands footer.
  `TestAllHelpAvoidsMiddleDots` exempts the prompt page: its EXAMPLE quotes `coop prompt`'s own
  output, which this card's last bullet already allows.
- 2026-09-11 — refined uppercase scope after the user rejected uppercase runtime edit/run
  instructions. Swept preset creation, account actions, service hints and help examples; retained
  formal reference headings while turning runtime guidance into direct prose. Retired task flags
  has no replacement help page; the remaining full manual stays derived from its source pages.
- 2026-09-11 — superseded the topic-page Title-case exception after the user's full quick-review
  correction. Swept provider/model/init/preset pages, task shortcuts, network how-tos, and the
  complete manual in the CLI design task; normalized headings and labeled help pointers.
  Runtime implementation remains a separate task gate, not a claim this rule is enforced.

### Earlier history

These entries record earlier decisions; the current rule above supersedes conflicting guidance.

- 2026-09-11 — added the topic-page tier from the approved per-agent/preset transcripts: Title-case
  headings and a closing pointer instead of UPPERCASE headers and the all-commands footer. Swept
  every page rendered through `printCommandHelp`: only the agent pages, `presets`, and the preset
  projection are self-contained today; the command index and every group page keep the reference
  shape unchanged.
- 2026-09-03 — added `forkHelpText` and both test files to `sources`; replaced the false claim that
  `TestHelpRowsAlign` enforced the whole card with an exact test-to-claim map, and set `check: none`
  because the focused regressions do not enforce every page-level claim.
- 2026-08-25 — removed the Fleet-only long verb-list exception, shortened the direct-fork rows,
  and extended `TestHelpRowsAlign` from the top-level index to `forkHelpText`; both surfaces now
  enforce the 32-rune command-cell rule.
- 2026-08-10 — path-only: `forkHelp`/`forkHelpText` stayed in cli as
  `internal/cli/fork_cmd.go` while the `·`-bearing runtime paths (`forkBriefAt`, the merge prompt)
  left for `internal/forkctl`. The guard is unchanged; its second half now points at two files.
- 2026-06-17 — created
- 2026-07-11 — revised
- 2026-08-06 — card metadata added (format v1); body unchanged
