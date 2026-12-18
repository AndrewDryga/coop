---
name: usage-placeholder-style
description: "usage metavariables use angle brackets and stable names; optionality stays outside the placeholder"
scope: cli-grammar
sources: [internal/ui/usage.go, internal/cli/help.go, internal/cli/usage.go, internal/cli/target.go, internal/cli/fork_cmd.go, internal/cli/presetcmd.go, internal/cli/commands.go, internal/cli/acp_cmd.go, internal/cli/loop_cmd.go, internal/cli/models.go, internal/cli/profiles.go, internal/cli/completion.go, internal/cli/session_connect.go, internal/tasks/cmd.go, internal/tasks/backlog.go, internal/forkctl/rm.go, internal/forkctl/review.go, internal/forkctl/merge.go, internal/forkctl/supervise.go, internal/consult/wrapper.go, internal/preset/wrapper.go, internal/cli/conformance_test.go]
check: none
updated: 2026-12-18
---

# Put usage metavariables in angle brackets and name them consistently

In `Usage:` lines, synopsis rows, and usage errors, a replaceable value uses `<angle-brackets>`.
Optionality wraps the whole token (`[<agent>]`), alternatives stay inside one token
(`<target|preset>`), and repetition uses ASCII `...` (`[<path>...]`). Literal flags and verbs remain
literal.

Use these established names:

| Value | Placeholder |
| --- | --- |
| command and trailing arguments | `<command>`, `<args>...`, or the established raw-command `<cmd...>` |
| co:op/provider argument groups | `<coop-flags>`, `<agent-args>...` |
| coding agent or account | `<agent>`, `<account>` |
| stored credential | `<credential>` |
| model, target, preset | `<model>`, `<target>`, `<preset>`, `<target|preset>` |
| fork or other resource name | `<name>` |
| hostname | `<host>` (`--allow-domain <host>`, `coop net blocked <host>`) |
| filesystem path | `<path>` or `<absolute-path>` when absoluteness is required |
| task/ref/count/shell | `<task-id>` in a usage error, `<id>` inside a task page, `<ref>`, `<n>`, `<bash|zsh>` |
| an option group too long to spell out | `[<options>]` |
| structured task fields | `<title>`, `<project>`, `<context>`, `<acceptance>`, `<approach>`, `<subtask>` |
| prompt text | `<prompt>` |

A target is `<agent>[:<model>][/<effort>][@<account>]`. A preset is never a target, so a slot that
takes either says `<target|preset>` on every page, the menu and ACP included. `--peer <target>`
takes no `@account`: peers share the run's accounts. An account is `<account>`, never
`<credential>` inside a target, and an agent is `<agent>`, never `<provider>`.

Provider literals may replace `<agent>` when listing the closed accepted set, for example
`<antigravity|claude|codex|grok>`. A usage error that interpolates an actual chosen value may print that
value literally; it is no longer a metavariable.

Inside a page where every value is the same kind of thing, the resource-name form is the plain one:
`coop help presets` writes `coop presets <name>` / `coop presets init [<name>]` / `coop help <name>`
because the page is about presets and nothing else. `<preset>` stays the placeholder everywhere the
slot competes with another kind of value (`coop <target|preset>`, the top-level rows) and in a
presets usage error about an existing preset (`coop presets [init] [<preset>]`). `presets init`
names a new preset, so its own error keeps `[<name>]`, as `TestCLIConformance` in
conformance_test.go pins.

**Why:** bare forms such as `[agent [credential]]`, `[name]`, `[paths...]`, and single-letter
placeholders make values look like fixed syntax and force users to learn several spellings for the
same slot. The vocabulary is intentionally descriptive, not artificially frozen: current commands
legitimately need paths, refs, task fields, and argument groups that the old table omitted.

**How to apply:**
- Reuse the nearest semantic placeholder before adding a new one; never abbreviate a value to one
  letter.
- A shared usage error carries the owning command's syntax as DATA (`internal/ui/usage.go`), so the
  placeholder is written once per command, next to its parser — not re-spelled per error.
- Keep `...` outside a closing angle bracket for repeated individual values. Preserve `<cmd...>`
  only for the established raw-command tail, where command and arguments are intentionally one slot.
- `TestCLIConformance/usage_metavariables` pins the public forms that previously drifted, and its
  target-placeholder subtest covers launch/peer grammar. The card remains `check: none` because
  provider-specific usage errors are not exhaustively parsed; review still owns the full rule.

Related: [[help-output-style]].

## Changelog
- 2026-12-05 — the closed agent set is now antigravity, claude, codex and grok.
- 2026-11-17 — the card said every presets usage error writes `<preset>`; `presets init`'s own error writes `[<name>]`, as the code and conformance test do. Reworded the card to match (audit find C3-24).
- 2026-11-03 — the owner's manual test found one value spelled several ways: the menu defined a
  target as "an agent, a preset, or a model" beside `<target|preset>` rows, the menu and ACP said
  `<agent|preset>`, ACP said `--peer <agent>`, usage said `<provider>[@credential]`, and six pages
  wrote `[options]`. Added the target/peer/account definitions above and `<host>`, and retired
  the 2026-09-11 ACP exception below: ACP now says `[<target|preset>]` and `--peer <target>`. Swept
  the whole manual plus the usage and peer errors: the menu note, menu rows, ACP, models, eval
  run, usage (page and `usageSyntax`), the invalid-peer hint in target.go and the six
  `[options]` pages now agree. TestCLIConformance checks the full manual for `[options]`,
  `[@credential]`, `<provider>` and `<agent|preset>`.
- 2026-09-11 — the approved ACP page names every selectable value `<agent>` (`coop acp
  <agent|preset> [options]`, `--peer <agent>`): the whole page is about which agent runs an editor
  session, and its own examples put a full target in that slot — the same-kind-of-thing clause
  above. `TestCLIConformance/target_placeholders` exempts that one page and pins its canonical form;
  every other surface still says `<target>`. `coop worker connect --config <absolute-path>` is
  retired with the command; `coop sessions connect --config <path>` resolves a relative path itself,
  so the page no longer demands an absolute one.
- 2026-09-11 — the approved shared error transcripts set two forms this table did not have:
  `coop tasks claim <task-id>` (a usage error names the KIND of id, since the command path is the
  only other context the reader has) and `coop login <agent>[@<account>]` (the missing-argument
  error names the slot; the login page still spells the closed provider list). `[<options>]` is
  recorded from the reviewed pages for an option group too long to spell out in a usage line. The
  task PAGES keep `<id>` — they are rewritten with their own review slice; swept the tasks family
  and left that mismatch deliberate and flagged rather than half-renaming it here.
- 2026-09-11 — recorded the approved presets page's `<name>` slot (the page's only value is a
  preset) and pinned it in `TestCLIConformance/usage_metavariables`. Swept the rest of the presets
  surface: the top-level row, `coop <target|preset>`, and every `coop presets` usage error still
  say `<preset>`, so the two forms never appear in the same sentence.
- 2026-09-03 — corrected the audited co:op help/parser and shipped wrapper forms, expanded the
  honest vocabulary, and added a focused conformance regression. Kept `check: none` because that
  test deliberately does not claim exhaustive provider-argument parsing.
- 2026-08-26 — added focused target/peer placeholder coverage to `TestCLIConformance`.
- 2026-08-09 — normalized Unicode ellipses, task-field abbreviations, and task title usage.
- 2026-07-02 — created; revised 2026-07-11.
