---
name: command-output-tiers
description: "Unprefixed human output, truthful progress, useful results, and readable consequences"
scope: cli-output
sources: [internal/ui/ui.go, internal/ui/usage.go, internal/ui/section.go, internal/box/launch_sections.go, internal/box/run.go, internal/cli/launch_box.go, internal/cli/commands.go, internal/cli/session_cmd.go, internal/cli/models.go, internal/cli/eval_cmd.go, internal/forkctl/merge.go, internal/forkctl/rm.go]
check: "go test ./internal -run TestRefusalsUseTheSharedBlock"
updated: 2026-12-18
---

# Command output: no prefixes, useful results, truthful progress

- Do not prefix human content with `coop:`, including after provider/build output. The command
  and concrete headings identify the speaker. Do not rewrite provider bytes or machine schemas.
- The desktop terminal handles cursor movement and erasure for live progress. Preserve
  intentional blank lines and let the command redraw. Announce a rebuilt image once,
  even when launch verifies it again.
- Active setup/launch work uses sentence-case sections with indented results. Reserve ✓ for
  a proved success, ⚠ for an actual caution, and ✗ for failure. `Starting Codex` has no success
  icon: the provider session has not yet completed.
- State what has actually happened. `The co:op box has stopped` follows confirmed stop, never
  the event that merely begins cleanup. Immediately after the provider exits, say
  `Stopping Claude Code` (using the selected product name) before waiting for owned cleanup.
  A Ctrl-C that only cancels a provider prompt must not announce shutdown.
  Separate process exit, stopped box, and remaining resource cleanup.
- Announce a catalog fetch before waiting for it. A current cached list is a passive read and
  needs no progress line; a due or forced refresh is active work, even when it succeeds.
- Output states facts and the next command. Do not print a sentence that explains what the figures
  already show, gives general advice, or says what co:op does not do. Cut "An error means no graded
  verdict was obtained", "Check the recorded cause before starting another paid run" and "co:op does
  not pick a winner"; keep `For sign-in or quota errors: coop credentials <agent>`. Never mention a
  capability that does not exist: "no preregistered decision rule is recorded" implied one.
- Passive inspection shows useful facts and only-present issues, not ten healthy statuses.
  Doctor and active qualification still show the checks the user requested.
- Avoid routine current-directory headers and default image labels. Show paths when they
  identify an actionable file, different scope, ambiguity, or an exact destructive target.
  Show a nondefault image/fallback when it materially affects the operation or its evidence.
- Use blank lines between sections, two-space nesting, and six-space error causes. Standalone
  footer actions start at column zero. Indentation must mean actual nesting, not decoration.
- In an interactive launch, use the same section formatter for the project image, protection
  checks and published links. Leave one blank line between blocks and before the dev server's
  own output. A skipped step contributes no whitespace.
  Independent service warnings are separate paragraphs too: a network summary, hidden-file
  notice and service-start failure each need a blank line between them. Keep loop warnings
  nested in their existing service section, without changing provider or protocol bytes.
  A confirmation is a section only when it asks: `--yes` prints no question, so print the blank
  line after the gate only when it asked (`if !yes`), or the blank lines around it stack.
- Rejected input is data, not a sentence a parser writes: build a `ui.UsageError` (the command
  path, the offending token, a usage line) and let it render — a leading blank line, one red `✗`
  headline naming the full command, an optional six-space cause stating the actual constraint,
  then aligned `Did you mean:` / `Usage:` / `Example:` / `Help:` rows; exit 2, stderr only.
  `internal/ui/usage.go` holds the constructors; `internal/cli/testdata/approved` pins the bytes.
- A command that could not do its job uses that same block (`ui.CommandFailed`) and exits 1: a
  person reads both the same way, and the exit code is what a script has to tell them apart.
  A library below the CLI reports the parts as data (`config.Failure`, `project.FileError`) and
  `asUsage` in `internal/cli/cli.go` draws them — rendering stays at the edges
  ([[internal-import-dag]]). The cause never echoes the value it refused: a settings file and the
  environment both carry tokens, and the person already knows what they typed.
- A deletion preview asks about a future action. Say "permanently delete" or "will be deleted",
  never "deleted" before confirmation. Put exact affected resources in a short list, followed
  by a simple confirmation. Do not repeat the same threat in three headings or list unrelated
  kept resources. Group retained data only when it resolves a real ambiguity.
- Runtime next actions are ordinary prose, not uppercase pseudo-option sections: "Please edit
  the preset template: <path>" and "To run it, use:". Keep short identity once where useful:
  "Signing in to claude@work", not a provider heading plus an account ledger.
- Network wording names the real concept: network access for mode; network rules for approved
  selectors/protocols/ports; network traffic for allowed/blocked activity; remote address for
  a recorded hostname/IP/port. Never use "website" as a synonym for an IP or ICMP rule.
- Active launch uses "Configuring network access" in every mode. A config file supplies the
  rules; it is not the component that enforces them.
- Bulk user-managed exceptions belong in an editable file with stable entries, not a hundred
  per-item commands. Precise scope and persistence are part of the design, not cosmetic labels.
- Actionable details beat state ledgers: account detail gives launch/default/sign-in actions;
  preset lists explain the lead/roles relationship; AI-facing helper results report actual work
  rather than repeating the lead's standing instructions.
- Green success, amber warning, red error, cyan emphasis, dim optional hints. Do not dim error
  causes or remedies. Pad columns before styling; preserve meaning without color and in pipes.
- Derive next actions from actual state and label them. Keep setup's per-file logs subordinate
  to meaningful results; never repeat a redundant final "all okay" ledger.

**How to apply:** reuse the existing UI helpers and renderers; change their prefix behavior
as needed rather than introducing another styling layer. Keep raw command output, ACP, JSON,
completion scripts, and supervised bounded logs on their existing streams. An in-app task design
is not proof the live helpers conform; regression tests must exercise all output tiers.
TestRefusalsUseTheSharedBlock (`go test ./internal`) fails on any ad-hoc refusal: an error opening
with a lowercase "coop …", `return 2` with a hand-written error, a lowercase `ui.Error`.
`UsageError.Render` and the Alert, Failure, Warning and Fail blocks escape control characters in
every value. A line break stays one, so a cause quoting text a box chose goes through the CLI's
`safeErrorText` first, which escapes a break inside a quoted path.

See also [[help-output-style]] and [[no-color-in-width-fields]].

## Changelog
- 2026-12-15 — the desktop console recorded every BuildKit redraw. The owner wanted
  native progress. Checked project and base builds, dependency startup and loop status.
  Background builds that already request plain logs keep them.
- 2026-12-15 — the owner's dev server transcript had two gaps before the ports and none
  before secret protection. Checked normal and watched starts, dependency and Compose
  output, image reuse and rebuilds, and filtered, open, native and Apple publishing.
  The launch now groups named links together immediately before startup.
- 2026-12-11 — a launch that stopped on a `ui.CommandFailed` drew it twice: squeezed onto the
  section's "Could not start" line, then as the CLI's block, which `reportExit` draws for every
  usage error. `launchSections.failed` now leaves a `ui.UsageError` that is the whole failure to
  the CLI, as it already did a mount refusal and an unreadable `.coopignore`. Joined with a cleanup
  failure it still prints both, since `asUsage` draws the block alone and would drop the other
  cause (`TestUsageRefusalHasOneRenderer`).
- 2026-12-01 — added "facts and the next command" after the owner called the notes under
  `coop eval compare` slop. Swept `coop eval run`, `inspect` and `compare`: removed seven
  explanatory sentences and the line about a decision rule co:op cannot record. Other commands are
  not swept yet.
- 2026-11-03 — converted the last 62 counted refusals (`coop fork`, forkctl, the `coop tasks` claim,
  lease, block and decisions parsers, `coop net` outside a project, `coop context`), so the check has
  no allowance table left. Traced first: nothing compares these texts except tests. The blocks now
  escape their values, because `reportExit`'s plain-line path did and they did not (a project route
  naming a file with an escape sequence reached the terminal through `coop context`).
- 2026-11-03 — a manual test listed refusals still printed as one lowercase `✗` line. Moved into
  the shared block: task IDs that match no task or several (now exit 2, with the family's listing
  or the matches), `tasks add` structured flags, `--project`, `--tasks`/COOP_TASKS outside the
  repository, the umbrella queue choice, `tasks rm` arguments, `tasks watch` options, every piped
  deletion without --yes (`ui.ConfirmationRequired` for tasks, backlog and fork), `coop context`
  options and paths, the `fork rm` uncommitted/unmerged guard, `fork merge` without a terminal
  (exit 2, as other unconfirmed deletions), `sessions quiescence` on a missing store (names the
  file, not `lstat`), the sessions parsers, `sessions connect` without `--controller` or with a
  non-https address (now exit 2, refused before a service starts, the address not echoed), and
  `coop eval run` with an unknown suite or a preset in an agent suite (now exit 2). Added
  TestRefusalsUseTheSharedBlock: swept internal/ and recorded 62 left in 16 files (the claim,
  block, decisions and lease parsers, most of `coop fork`, net check). check stays none: it
  catches three shapes, not every ad-hoc sentence. `coop net runs` outside a project is still a
  one-line refusal, left for the net owner.
- 2026-11-03 — a manual test found `coop eval run core nosuchagent` saying "No preset named" and
  exiting 1. A who-runs word that names neither an agent nor a preset is now `unknownWhoErr`
  ("Unknown agent or preset … for <command>", exit 2), drawn by `loadRunPreset` for loop, acp,
  fork, eval and loop.yaml's work.agent; `coop presets <name>` keeps "No preset named". eval's
  configuration refusals now return `refusalExit`, so a missing account or malformed target exits
  2 there as everywhere else, and an account a failed listing hides still exits 1.
  TestEvalRunRefusesAnUnknownAgentOrPresetAsInput and TestAccountRefusalsNameAFailedListing pin it.
- 2026-11-02 — announce filtered cleanup immediately, replacing the old two-second timer, and
  separate the independently rendered project summary from Protecting secrets. Swept launch,
  filtered cleanup and open-run exit: the open --rm path already returns after removal; quiet,
  batch and ACP narration stay silent. TestLaunchStoppingImmediatelyPrecedesCleanup,
  TestLaunchSectionsAreSilentOutsideInteractiveRuns and
  TestReviewedProjectBuildExecutesOnlyItsPrivateSnapshot pin these boundaries.
- 2026-10-17 — the 2026-08-09 sweep entry names `cmdSign`, `startUpdateCheck` and `cli.Main` instead
  of line numbers.
- 2026-10-17 — at a terminal, `coop fork rm <name> --force` ran its answered question straight
  into the forced stop's `Stopping fork <name>`. rm now prints one blank line after an answered
  question (`if !yes`) and one after the stop's lines, and none before `✓ Deleted fork`.
  TestForkRmYesPrintsOneBlankLineBetweenSections, now TestForkRmPrintsOneBlankLineBetweenSections,
  pins --yes and an answered question, each with and without a forced stop, and a declined one; a
  test answers through `Control.askDelete`, as forkctl cannot reach `ui.confirmInput`. Only the
  stop and two service-teardown warnings print between the question and the result; those
  warnings now sit directly above `✓ Deleted fork` on every path, as they did before only with
  `--yes` and no stop (queued: 2026-10-17-separate-the-service-teardown-warnings-from-coop).
- 2026-10-17 — `coop fork <name> --fresh` prints one blank line after an answered question and
  one after a forced stop's own lines; the earlier check of `--fresh --yes` missed that a forced
  stop's `✓ Fork <name> stopped` ran straight into `Creating fork:`. The question is read through
  `askTerminal`, as `coop down` reads its own, so TestForkFreshPrintsOneBlankLineBetweenSections
  pins all four cases (`--yes` or answered, with or without a forced stop). The same gap in
  `coop fork rm`'s answered question before a forced stop is queued.
- 2026-10-17 — applied the 2-versus-1 split to configuration: a `.agent/loop.yaml` or preset that
  does not load exits 1 (a command that could not do its job, as `config.Failure` already did), and
  only a preset name nothing defines exits 2. `presetLoadErr` draws both (UsageError /
  CommandFailed) and every caller returns `refusalExit`: loop, acp, fork, `coop <preset>`,
  `coop presets <name>`, `coop help <name>` and loop.yaml's work.agent; eval already used 1 and
  now refuses a loop recipe that does not parse before any trial (`loopcfg.Parse`).
- 2026-10-17 — `coop fork rm <name> --yes` now guards its blank line before `✓ Deleted fork` the
  same way, keeping it when a forced stop printed its own lines first;
  TestForkRmYesPrintsOneBlankLineBetweenSections pins both. `coop fork <name> --fresh --yes` was
  checked: its preview's blank line is followed directly by `Creating fork: <name>`, one blank line
  between sections. The interactive `--fresh` misses the blank after its answered question (queued).
- 2026-10-17 — `coop fork merge --yes` printed two blank lines where its delete question would
  stand: before `✓ Deleted fork`, and before the first fork of `--all`. Fixed both with the
  `if !yes` blank line named above; TestForkMergeYesPrintsOneBlankLineBetweenSections pins the
  bytes. Swept every `ui.DestroyGate` caller: credentials rm and `coop down --delete-volumes`
  already guard theirs; tasks rm, backlog rm, the isolated merge and the orphaned-state branch of
  fork rm print no blank line after the gate. `coop fork rm <name> --yes` still prints two before
  `✓ Deleted fork` (reported for the queue); `coop fork <name> --fresh --yes` hands over to the
  fork's launch output, not checked.
- 2026-09-27 — required visible model-catalog refresh and applied the existing grouped-spacing
  rule to eval plan previews. Swept the model menu and eval plan/result renderers; the menu's due
  refresh and the plan's section boundaries were the two gaps, while results already group output.
- 2026-09-13 — user showed adjacent network/hidden-key/start-failure text without separators.
  Swept services.go and launch_sections.go: fixed the hidden-file notice and interactive failed/
  skipped paths; loop service warnings already have their own nested section and stay unchanged.
  TestHiddenServiceFileNoticeGoesToTheUserNotTheComposeWriter reproduces the exact combined
  sequence; TestInteractiveServiceWarningsAreSeparateParagraphs pins the sibling skipped case.
- 2026-09-11 — the shared shapes this card describes now EXIST, so a slice stops hand-rolling them:
  `ui.Failure` is a runtime failure in the `ui.UsageError` block (headline, six-space cause that may
  be several lines, two-space rows; an empty label renders as plain prose); `ui.Warning` is the same
  block at column zero with ⚠, for something that did not stop the command; `ui.Heading` is
  `ui.Section` without the leading blank, for the FIRST section of a command's output — a narration
  tracks "have I opened one yet" itself (`launchSections.section`) instead of every command starting
  with a stray empty line. The box-stop rule is implemented: `launchSections.stopped` prints
  `The co:op box has stopped — <reason>.` only after the teardown this process owns confirms removal,
  and `stopping()` says `Stopping the co:op box…` only when that teardown outlasts its threshold.
  Swept: the launch narration, the ACP trace/session-restore copy (which writes the same bytes by
  hand — `internal/acpproxy` may not import `internal/ui`), sessions doctor/compact/policies, sign,
  and the serve-port and services adjuncts. Remaining `coop:`-era text: none in human output.
- 2026-09-11 — the shared input-error renderer (a2cfb50, `ui.UsageError`) joins the card as the one
  shape rejected input takes; its fixtures are gated byte for byte.
- 2026-09-11 — second full correction batch: swept login, preset, loop, deletion, network and
  session fixtures. Made pre-delete tense explicit, simplified runtime next actions, normalized
  network rule/traffic/address terms, and moved hash-heavy settings behind useful permissions.
  The network half of that sweep has now SHIPPED: `Configuring network access`, `Applied N approved
  network rules`, network access/rule/traffic/remote address throughout the `net` family, and no
  "website" left in launch_sections, net_approve, the net help pages, init or the generated
  project.yaml comments. Its fixtures are gated in `internal/cli/testdata/approved`.
- 2026-09-11 — superseded the old single-`coop:` anchor and after-provider exception. Swept
  launch/teardown, task/watch, account/preset, network, services/build/doctor, session and helper
  examples in the CLI design task. Removed routine scope/image noise; tied completed-stop copy
  to stop evidence; grouped deletion consequences. Existing UI source still needs the task's
  implementation and rendering tests; `check: none` does not claim a new gate.

### Earlier history

These entries record earlier decisions; the current rule above supersedes conflicting guidance.

- 2026-09-10 — added the interactive-launch sections tier (`ui.Section`/`Pass`/`Caution`/`Fail`,
  `ui.Reported`) from the network-output redesign: the user asked for named sections instead of
  isolated `coop:` status lines and a `coop build` nag on every launch. Swept `internal/box/run.go`
  and `internal/cli/commands.go`: the `shadowed N secret path(s)` and skew-nudge `ui.Info` lines
  became sections on the interactive path; the loop/ACP/quiet paths keep theirs by design.
- 2026-08-25 — replaced Fleet watch examples with the surviving task watch standalone result;
  output-tier guidance is unchanged.
- 2026-06-19 — created
- 2026-07-04 — revised
- 2026-08-06 — card metadata added (format v1); body unchanged
- 2026-08-09 — validate-on-write backfill: swept `cmdInit` (the rule's own canonical example,
  commands.go) and catalogued every `ui.Info` call site across internal/cli (~80 hits) by containing
  command. 2 violations found: (1) internal/cli/sign.go's `cmdSign` — `coop sign` (a standalone,
  non-interleaved result command) uses `ui.Info("nothing to sign...")`; its own sibling success path
  right after correctly uses `ui.OK(...)` — the null-result line should be `ui.Note` per the
  "standalone result" tier, not the `coop:`-anchored voice. (2) commands.go's `cmdInit` fires 2 (3
  for a monorepo) sequential `coop:`-prefixed `ui.Info` lines back to back ("monorepo: ...",
  "scaffolded into ...", "per-agent dirs: .../no agents signed in...") instead of the rule's
  prescribed single closing anchor. Both queued for the lead. Not flagged: the once-daily
  update-notice (`startUpdateCheck` in updatecheck.go, deferred after every command by `cli.Main`)
  also fires `ui.Info` after standalone commands — judged defensible, since it's a cross-cutting
  aside orthogonal to the invoked command's own tiering, not a violation of this rule.
- 2026-08-09 — fixed sweep: sign.go's nothing-to-sign line is now `ui.Note`, matching its sibling
  `ui.OK` on the success path. `cmdInit` now closes on exactly one `ui.Info` anchor
  ("already initialized at .../scaffolded into ..."): the monorepo member-count line and the
  per-agent-dirs/no-agents-signed-in line are demoted to `ui.Detail`, moved ahead of the anchor so
  the dim log still reads top-to-bottom before the closing line; the `ui.Warn` for an unregistered
  subproject is untouched (a real warning, not part of this violation). No output-assertion test
  covered either exact string (grepped *_test.go and testdata; `TestInitNextSteps` only exercises
  the `initNextSteps` helper, not `cmdInit`'s printed lines) — none to update. `cmdInit` is once
  again the rule's own compliant example.
